package playback

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestAutoHigh10ChecksRotationBeforeServing(t *testing.T) {
	for _, tc := range []struct {
		name, proof, packet string
		replace, mixed      bool
	}{
		{"verified", "72x128", "13824, 0x7aa2e446", false, false},
		{"wrong pixels", "72x128", "13824, 0x00000000", false, true},
		{"replaced during launch", "72x128", "13824, 0x7aa2e446", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, f, _ := autoHigh10Fixture(t, false)
			opts.OutputDir = filepath.Join(t.TempDir(), "out")
			if err := os.Rename(f.path, f.path+".probe"); err != nil {
				t.Fatal(err)
			}
			deviceFailure := tc.name == "wrong pixels"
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

func TestCheckHigh10SourceCachesByFileIdentity(t *testing.T) {
	opts, _, _ := autoHigh10Fixture(t, false)
	opts.HWAccel = transcodeHWNVENC
	probeLog := opts.InputPath + ".probes"

	first := opts
	if !checkHigh10Source(t.Context(), &first) {
		t.Fatal("first checkHigh10Source = false, want true")
	}
	second := opts
	if !checkHigh10Source(t.Context(), &second) {
		t.Fatal("second checkHigh10Source = false, want true")
	}
	data, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatalf("read probe log: %v", err)
	}
	if count := len(strings.Split(strings.TrimSpace(string(data)), "\n")); count != 1 {
		t.Fatalf("expected cached checkHigh10Source to invoke ffprobe once for unchanged file, got %d", count)
	}

	// Changing the file's size/mtime invalidates the cache and triggers a fresh probe.
	if err := os.WriteFile(opts.InputPath, []byte("updated-high10-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	third := opts
	if !checkHigh10Source(t.Context(), &third) {
		t.Fatal("third checkHigh10Source after file update = false, want true")
	}
	data, err = os.ReadFile(probeLog)
	if err != nil {
		t.Fatalf("read probe log after update: %v", err)
	}
	if count := len(strings.Split(strings.TrimSpace(string(data)), "\n")); count != 2 {
		t.Fatalf("expected invalidated checkHigh10Source to probe again (2 total), got %d", count)
	}
}
