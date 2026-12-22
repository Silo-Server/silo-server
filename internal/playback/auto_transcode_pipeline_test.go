package playback

import (
	"context"
	"errors"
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

func autoHigh10Fixture(t *testing.T, unsupportedDecoder bool) (TranscodeOpts, fakeFFmpegBinary, func(int, string, string)) {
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
	config.high10Unsupported = unsupportedDecoder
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

func TestAutoHigh10MissingOptionsSkipProvisionalLaunch(t *testing.T) {
	for _, option := range []string{"-silo_autorotate_cuda", "-abort_on partial_hls"} {
		t.Run(option, func(t *testing.T) {
			opts, f, _ := autoHigh10Fixture(t, false)
			probe := successfulNVENCProbe()
			probe.high10NVDEC = true
			probe.high10MissingOption = option
			writeFakeFFmpegScript(t, f.path, f.logPath, probe)

			// Both filters exist on older binaries. A missing switch
			// disqualifies the binary on every device, even after the
			// retry window for transient probe failures.
			now := time.Now()
			hwProbeNow = func() time.Time { return now }
			start := func(_ context.Context, current TranscodeOpts) (*TranscodeSession, error) {
				assertAutoTranscodePath(t, current, transcodeHWNVENC, true)
				dir := t.TempDir()
				session := fakeStartupSession(t, current, dir, true, false)
				return session, os.WriteFile(filepath.Join(dir, "seg_00000.ts"), []byte("media"), 0o600)
			}
			for _, device := range []string{"0", "1"} {
				opts.HWDevice = device
				p := NewCatalogAutoTranscodePipeline(t.Context(), opts)
				session, err := StartReadyTranscode(t.Context(), p, TranscodeStartup{Start: start})
				if err != nil {
					t.Fatal(err)
				}
				_ = session.Close()
				now = now.Add(hwProbeNegativeTTL + time.Second)
			}
			if _, err := os.Stat(opts.InputPath + ".probes"); !os.IsNotExist(err) {
				t.Fatal("read a source for an unsupported binary")
			}
			log := fakeFFmpegLog(t, f)
			if strings.Count(log, option) != 1 || strings.Contains(log, "data:video/h264") {
				t.Fatalf("wanted a single option check and no decoder probes, got %s", log)
			}
		})
	}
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

func TestAutoHigh10ChecksRotationBeforeServing(t *testing.T) {
	for _, tc := range []struct {
		name, proof, packet string
		replace, mixed      bool
	}{
		{"verified", "72x128", "13824, 0x7aa2e446", false, false},
		{"only a header", "72x128", "", false, true},
		{"wrong pixels", "72x128", "13824, 0x00000000", false, true},
		{"short frame", "72x128", "1, 0x7aa2e446", false, true},
		{"wrong rotation", "228x128", "43776, 0xea62285b", false, true},
		{"replaced during launch", "72x128", "13824, 0x7aa2e446", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, f, _ := autoHigh10Fixture(t, false)
			opts.OutputDir = filepath.Join(t.TempDir(), "out")
			if err := os.Rename(f.path, f.path+".probe"); err != nil {
				t.Fatal(err)
			}
			deviceFailure := tc.name == "wrong pixels" || tc.name == "wrong rotation"
			if deviceFailure {
				// The standalone check confirms the same frame, independently
				// of the media file.
				probe, err := os.ReadFile(f.path + ".probe")
				if err != nil {
					t.Fatal(err)
				}
				corrupt := strings.NewReplacer("72x128", tc.proof, "13824, 0x7aa2e446", tc.packet).Replace(string(probe))
				if err := os.WriteFile(f.path+".probe", []byte(corrupt), 0755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("SILO_TEST_DIMENSIONS", tc.proof)
			t.Setenv("SILO_TEST_PACKET", tc.packet)
			t.Setenv("SILO_TEST_REPLACE", "")
			if tc.replace {
				t.Setenv("SILO_TEST_REPLACE", opts.InputPath)
			}
			// Even a complete playlist cannot certify the rotation path.
			script := `#!/bin/sh
case "$*" in
  *"-f hls "*) ;;
  *) exec "$0.probe" "$@" ;;
esac
echo segment > seg_00000.ts
printf '%s' '` + startupTestManifest + `' > stream.m3u8
case "$*" in
  *"data:video/h264"*)
    if test -n "$SILO_TEST_REPLACE"; then echo replacement > "$SILO_TEST_REPLACE"; fi
    echo "#dimensions 0: $SILO_TEST_DIMENSIONS"
    if test -n "$SILO_TEST_PACKET"; then echo "0,          0,          0,        1,    $SILO_TEST_PACKET"; fi
    ;;
esac
`
			if err := os.WriteFile(f.path, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			p := NewCatalogAutoTranscodePipeline(t.Context(), opts)
			session, err := StartReadyTranscode(t.Context(), p, TranscodeStartup{Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			assertAutoTranscodePath(t, session.Opts(), transcodeHWNVENC, tc.mixed)
			if deviceFailure {
				later := time.Now().Add(hwProbeNegativeTTL + time.Second)
				hwProbeNow = func() time.Time { return later }
				assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, true)
				if strings.Count(fakeFFmpegLog(t, f), "data:video/h264") != 1 {
					t.Fatal("repeated a decoder check after a confirmed bad frame")
				}
			}
			if !tc.mixed {
				assertAutoTranscodePath(t, NewCatalogAutoTranscodePipeline(t.Context(), opts).Current(), transcodeHWNVENC, false)
				if strings.Contains(fakeFFmpegLog(t, f), "data:video/h264") {
					t.Fatal("a verified frame should avoid a separate process on both starts")
				}
			}
		})
	}
}

func TestAutoHigh10AbandonedStartCannotReturnUnverifiedVideo(t *testing.T) {
	for _, tc := range []string{"deadline", "cancel after playlist", "spawn failure"} {
		t.Run(tc, func(t *testing.T) {
			opts, _, _ := autoHigh10Fixture(t, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := NewCatalogAutoTranscodePipeline(ctx, opts)
			attempts := 0
			startup := TranscodeStartup{Start: func(_ context.Context, current TranscodeOpts) (*TranscodeSession, error) {
				attempts++
				switch tc {
				case "spawn failure":
					return nil, os.ErrNotExist
				case "cancel after playlist":
					dir := t.TempDir()
					session := fakeStartupSession(t, current, dir, true, false)
					if err := os.WriteFile(filepath.Join(dir, "seg_00000.ts"), []byte("media"), 0600); err != nil {
						t.Fatal(err)
					}
					cancel()
					return session, nil
				default:
					return fakeStartupSession(t, current, t.TempDir(), false, true), nil
				}
			}}
			if tc == "deadline" {
				startup.StageDeadline = time.Now().Add(-time.Second)
			}
			session, err := StartReadyTranscode(ctx, p, startup)
			if session != nil || err == nil || attempts != 1 {
				t.Fatalf("attempts = %d, session = %t, error = %v", attempts, session != nil, err)
			}
			var failure *TranscodeStartupError
			if tc == "deadline" && (!errors.As(err, &failure) || !failure.WasRunning) {
				t.Fatalf("deadline error = %v", err)
			}
			if tc == "cancel after playlist" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation error = %v", err)
			}
			assertAutoTranscodePath(t, p.Current(), transcodeHWNVENC, true)
		})
	}
}
