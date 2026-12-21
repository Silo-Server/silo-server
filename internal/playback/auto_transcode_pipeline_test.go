package playback

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func resolvedAutoOpts() TranscodeOpts {
	return TranscodeOpts{
		FFmpegPath:          "/usr/bin/ffmpeg",
		InputPath:           "/media/movie.mkv",
		HWAccel:             transcodeHWNVENC,
		SourceVideoCodec:    "hevc",
		SourceVideoProfile:  "Main",
		SourceVideoBitDepth: 8,
		TargetCodecVideo:    "h264",
		TargetResolution:    "720p",
	}
}

func TestAutoTranscodePipelineCachesOnlyFallbackSuccess(t *testing.T) {
	cache := newAutoTranscodePipelineCache()
	opts := resolvedAutoOpts()

	failed := newResolvedAutoTranscodePipeline(opts, cache)
	for range 2 {
		if !failed.AdvanceAfterFailure("0") {
			t.Fatal("expected fallbacks")
		}
	}
	// No RememberSuccess: failures and timeouts are never cached.
	assertAutoTranscodePath(t, newResolvedAutoTranscodePipeline(opts, cache).Current(), transcodeHWNVENC, false)

	fallback := newResolvedAutoTranscodePipeline(opts, cache)
	if !fallback.AdvanceAfterFailure("0") {
		t.Fatal("expected mixed fallback")
	}
	fallback.RememberSuccess()

	second := opts
	second.SessionID = "another-session"
	cached := newResolvedAutoTranscodePipeline(second, cache)
	cachedOpts := cached.Current()
	assertAutoTranscodePath(t, cachedOpts, transcodeHWNVENC, true)
	if cachedOpts.AvoidHWDevice != "0" {
		t.Fatalf("cached AvoidHWDevice = %q, want failed device", cachedOpts.AvoidHWDevice)
	}

	anotherFile := opts
	anotherFile.InputPath = "/media/another-file.mkv"
	assertAutoTranscodePath(t, newResolvedAutoTranscodePipeline(anotherFile, cache).Current(), transcodeHWNVENC, false)

	anotherTarget := opts
	anotherTarget.TargetResolution = "1080p"
	assertAutoTranscodePath(t, newResolvedAutoTranscodePipeline(anotherTarget, cache).Current(), transcodeHWNVENC, false)
}

func TestAutoTranscodePipelineCachedStartDoesNotExtendEntry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := newAutoTranscodePipelineCache()
	cache.now = func() time.Time { return now }
	opts := resolvedAutoOpts()

	fallback := newResolvedAutoTranscodePipeline(opts, cache)
	fallback.AdvanceAfterFailure("0")
	fallback.RememberSuccess()

	now = now.Add(autoTranscodePreferenceTTL - time.Minute)
	reused := newResolvedAutoTranscodePipeline(opts, cache)
	assertAutoTranscodePath(t, reused.Current(), transcodeHWNVENC, true)
	reused.RememberSuccess()

	now = now.Add(time.Minute)
	assertAutoTranscodePath(t, newResolvedAutoTranscodePipeline(opts, cache).Current(), transcodeHWNVENC, false)
}

func TestAutoTranscodePipelineCacheEvictsOldest(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := newAutoTranscodePipelineCache()
	cache.now = func() time.Time { return now }
	optsFor := func(index int) TranscodeOpts {
		opts := resolvedAutoOpts()
		opts.InputPath = fmt.Sprintf("/media/%d.mkv", index)
		return opts
	}
	for index := 0; index <= maxAutoTranscodePreferences; index++ {
		now = now.Add(time.Millisecond)
		pipeline := newResolvedAutoTranscodePipeline(optsFor(index), cache)
		pipeline.AdvanceAfterFailure("0")
		pipeline.RememberSuccess()
	}
	if got := len(cache.preferred); got != maxAutoTranscodePreferences {
		t.Fatalf("cache size = %d, want %d", got, maxAutoTranscodePreferences)
	}
	assertAutoTranscodePath(t, newResolvedAutoTranscodePipeline(optsFor(0), cache).Current(), transcodeHWNVENC, false)
	assertAutoTranscodePath(t, newResolvedAutoTranscodePipeline(optsFor(1), cache).Current(), transcodeHWNVENC, true)
	assertAutoTranscodePath(t, newResolvedAutoTranscodePipeline(optsFor(maxAutoTranscodePreferences), cache).Current(), transcodeHWNVENC, true)
}

func TestAutoTranscodePipelineCacheIsConcurrencySafe(t *testing.T) {
	cache := newAutoTranscodePipelineCache()
	var wg sync.WaitGroup
	for worker := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range 64 {
				opts := resolvedAutoOpts()
				opts.InputPath = fmt.Sprintf("/media/%d-%d.mkv", worker, index%8)
				pipeline := newResolvedAutoTranscodePipeline(opts, cache)
				if index%3 == 0 {
					pipeline.RememberSuccess()
					continue
				}
				pipeline.AdvanceAfterFailure("0")
				pipeline.RememberSuccess()
			}
		}()
	}
	wg.Wait()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.preferred) > maxAutoTranscodePreferences {
		t.Fatalf("cache size = %d exceeds bound", len(cache.preferred))
	}
}

func assertAutoTranscodePath(t *testing.T, opts TranscodeOpts, wantHWAccel string, wantSoftwareDecode bool) {
	t.Helper()
	if opts.HWAccel != wantHWAccel || opts.SoftwareVideoDecode != wantSoftwareDecode {
		t.Fatalf("path = hw_accel %q, software_decode %v; want %q, %v",
			opts.HWAccel, opts.SoftwareVideoDecode, wantHWAccel, wantSoftwareDecode)
	}
}

func autoHigh10Fixture(t *testing.T, missingOption bool) (TranscodeOpts, fakeFFmpegBinary, func(int, string, string)) {
	t.Helper()
	env := setupHWAccelTest(t)
	for _, path := range []string{defaultNVIDIAControlDevice, filepath.Join(env.devDir, "nvidia0")} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	withSDRCapabilitySeams(t, func() { siloScaleCUDASupported = supportsSiloScaleCUDA })
	config := successfulNVENCProbe()
	config.high10NVDEC = true
	config.high10MissingOption = missingOption
	f := writeFakeFFmpeg(t, config)
	opts := nvencSDRBaseOpts()
	opts.FFmpegPath = f.path
	opts.HWAccel = hwAccelAuto
	opts.SourceVideoProfile = "High 10"
	opts.SourceVideoBitDepth = 10
	opts.SoftwareVideoDecode = true
	opts.FastStart = true
	opts.InputPath = filepath.Join(t.TempDir(), "video.mkv")
	if err := os.WriteFile(opts.InputPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	writeSource := func(width int, stream, frame string) {
		t.Helper()
		probe := fmt.Sprintf(`#!/bin/sh
for input do :; done
echo source >> "$input.probes"
if test -f "$input.swap"; then mv "$input.swap" "$input"; fi
echo '{"streams":[{"codec_name":"h264","width":1920,"height":1080,"profile":"High 10","pix_fmt":"yuv420p10le","color_range":"tv","color_space":"bt709","field_order":"progressive","side_data_list":[%s]}],"frames":[{"width":%d,"height":1080,"pix_fmt":"yuv420p10le","color_range":"tv","color_space":"bt709","side_data_list":[%s]}]}'
`, stream, width, frame)
		if err := os.WriteFile(ffprobePathFromFFmpeg(f.path), []byte(probe), 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeSource(1920, "", "")
	return opts, f, writeSource
}

func TestAutoHigh10SkipsSourceOnCachedFailure(t *testing.T) {
	opts, f, _ := autoHigh10Fixture(t, true)
	opts.HWDevice = "1,0"
	check := func(want int) {
		t.Helper()
		assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, true)
		probes, err := os.ReadFile(opts.InputPath + ".probes")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(probes), "source"); got != want {
			t.Fatalf("source probes = %d, want %d", got, want)
		}
		if got := strings.Count(fakeFFmpegLog(t, f), "data:video/h264"); got != want {
			t.Fatalf("decoder probes = %d, want %d", got, want)
		}
	}
	check(1)
	check(1)
	opts.HWDevice = "0"
	check(2)
	InvalidateHWProbeCache()
	check(3)
}

func TestAutoHigh10RetainsMixedFallback(t *testing.T) {
	opts, f, writeSource := autoHigh10Fixture(t, false)
	for _, apply := range []func(*TranscodeOpts){
		func(o *TranscodeOpts) { o.SeekSeconds = 1 },
		func(o *TranscodeOpts) { o.StreamOriginSeconds = 1 },
		func(o *TranscodeOpts) { o.StartSegmentNumber = 1 },
		func(o *TranscodeOpts) { o.Reconstructed = true },
		func(o *TranscodeOpts) { o.FastStart = false },
		func(o *TranscodeOpts) { o.sdrCaps.siloScaleCUDA = sdrCapNo },
	} {
		x := opts
		apply(&x)
		assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), x).Current(), transcodeHWNVENC, true)
	}
	writeSource(1280, "", "")
	assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, true)
	writeSource(1920, `{"side_data_type":"Display Matrix"}`, "")
	assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, true)
	writeSource(1920, "", `{"side_data_type":"3x3 displaymatrix"}`)
	assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, true)
	if strings.Contains(fakeFFmpegLog(t, f), "data:video/h264") {
		t.Fatal("unrelated starts probed the High 10 decoder")
	}
	writeSource(1920, "", "")
	if err := os.WriteFile(opts.InputPath+".swap", nil, 0600); err != nil {
		t.Fatal(err)
	}
	assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, true)
	p := NewCatalogAutoTranscodePipeline(t.Context(), opts)
	first := p.Current()
	assertAutoTranscodePath(t, normalizeTranscodeOpts(first), transcodeHWNVENC, false)
	if cmd := strings.Join(buildFFmpegArgs(first), " "); !strings.Contains(cmd, "-silo_autorotate_cuda") || !strings.Contains(cmd, "-abort_on partial_hls") || strings.Contains(cmd, "-noautorotate") {
		t.Fatal("High 10 needs display orientation and partial segment protection")
	}
	if first.sdrCaps.siloScaleCUDA != sdrCapYes {
		t.Fatal("missing verified CUDA scaler")
	}
	assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, false)
	if strings.Count(fakeFFmpegLog(t, f), "data:video/h264") != 1 {
		t.Fatal("decoder verdict was not cached")
	}
	if NewRecipeCard(1, "p", 1, "", first).SoftwareVideoDecode {
		t.Fatal("successful GPU decode stored as software")
	}
	if !p.AdvanceAfterExit(first) {
		t.Fatal("missing CPU decode retry")
	}
	retry := p.Current()
	assertAutoTranscodePath(t, normalizeTranscodeOpts(retry), transcodeHWNVENC, true)
	if cmd := strings.Join(buildFFmpegArgs(retry), " "); strings.Contains(cmd, "-silo_autorotate_cuda") || strings.Contains(cmd, "-noautorotate") {
		t.Fatal("mixed retry lost software autorotation")
	}
	if !NewRecipeCard(1, "p", 1, "", retry).SoftwareVideoDecode {
		t.Fatal("dropped CPU fallback from recipe")
	}
	// A saved software decision cannot be lifted by current hardware support.
	opts.SoftwareVideoDecode = true
	assertAutoTranscodePath(t, NewAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, true)
}
