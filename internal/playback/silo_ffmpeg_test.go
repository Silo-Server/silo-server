package playback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func enableSiloSubtitlesForTest(t *testing.T) {
	t.Helper()
	prevCUDA := siloSubtitlesCUDASupported
	prevVT := siloSubtitlesVTSupported
	siloSubtitlesCUDASupported = func(context.Context, string, string) bool { return true }
	siloSubtitlesVTSupported = func(context.Context, string) bool { return true }
	t.Cleanup(func() {
		siloSubtitlesCUDASupported = prevCUDA
		siloSubtitlesVTSupported = prevVT
	})
}

// A short or stale first segment must not bypass the CPU startup buffer.
// Use a fixed clock so a slow filesystem cannot make the admission expire.
func TestFastSoftwareStartRequiresACompleteSegmentAndSpareCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		const first = "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.002,\nseg_00000.ts\n"
		writeManifestFixture(t, dir, first, "seg_00000.ts")
		opts := TranscodeOpts{
			InputPath: "/movie.mkv", HWAccel: HWAccelNone, FastStart: true,
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			SourceVideoWidth: 1920, SourceVideoHeight: 1080, SourceVideoProgressive: true, SourceFrameRate: 24,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "720p", TargetBitrateKbps: 2000,
			SegmentDuration: 2, TotalDuration: 60,
			sdrCaps: sdrCapabilityState{siloScale: sdrCapYes},
		}
		run := func() *TranscodeSession {
			return &TranscodeSession{opts: opts, running: true, outputDir: dir, generationStartedAt: time.Now()}
		}
		release := trackEncoder(opts, func() {})
		defer release()
		// An opening of black frames and stereo AAC can be faster to
		// encode than the first scene that follows it.
		setSize := func(n int64) {
			if err := os.Truncate(filepath.Join(dir, "seg_00000.ts"), n); err != nil {
				t.Fatal(err)
			}
		}
		setSize(61_000)
		if run().fastSoftwareSegment([]byte(first), 8) {
			t.Error("a nearly empty opening bypassed the startup buffer")
		}
		// At a very low ceiling, the audio and TS overhead alone can
		// clear the byte threshold without any video motion.
		limited := run()
		limited.opts.TargetBitrateKbps = 164
		limited.opts.TargetAudioBitrateKbps = 64
		setSize(27_260)
		if limited.fastSoftwareSegment([]byte(first), 8) {
			t.Fatal("a constrained stream lost its second segment of headroom")
		}
		setSize(520_000)
		for _, input := range []string{
			strings.Replace(first, "2.002", "0.25", 1),
			strings.Replace(first, "2.002", "NaN", 1),
			strings.Replace(first, "SEQUENCE:0", "SEQUENCE:1", 1),
			strings.Replace(first, "seg_", "elsewhere/seg_", 1),
			strings.Replace(first, "seg_", "#EXT-X-GAP\nseg_", 1),
		} {
			if run().fastSoftwareSegment([]byte(input), 8) {
				t.Fatalf("started on an incomplete or stale segment: %s", input)
			}
		}
		s := run()
		if s.fastSoftwareSegment([]byte(first), 7) {
			t.Fatal("skipped the buffer on a small CPU")
		}
		// An empty backend still encodes with libx264.
		releaseOther := trackEncoder(TranscodeOpts{TargetCodecVideo: "h264"}, func() {})
		busy := s.fastSoftwareSegment([]byte(first), 8)
		releaseOther()
		if busy || !s.fastSoftwareSegment([]byte(first), 8) {
			t.Fatal("expected early playback only after the competing encoder stopped")
		}
		s.generationStartedAt = time.Now().Add(-time.Minute)
		if !s.fastSoftwareSegment([]byte(first), 8) {
			t.Fatal("the advertised segment became unavailable after its admission window")
		}
		s.restarting = &restartFlight{}
		if s.fastSoftwareSegment([]byte(first), 8) {
			t.Fatal("the old generation was ready during a restart")
		}
	})
}

func TestDiscoverAndResolveFFmpegPathPrefersSiloFFmpeg(t *testing.T) {
	hasBoth := func(p string) (string, error) {
		if p == siloFFmpegPath || p == jellyfinFFmpegPath || p == homebrewFFmpegFullAppleSilicon {
			return p, nil
		}
		return "", errors.New("not found")
	}
	if got := discoverFFmpegPath("linux", "", hasBoth); got != siloFFmpegPath {
		t.Fatalf("linux discoverFFmpegPath() = %q, want %q", got, siloFFmpegPath)
	}
	if got := discoverFFmpegPath(darwinGOOS, "", hasBoth); got != siloFFmpegPath {
		t.Fatalf("darwin discoverFFmpegPath() = %q, want %q", got, siloFFmpegPath)
	}
	// A Mac node's own Silo FFmpeg wins over anything installed on the Mac.
	bundled := "/node/ffmpeg-test/bin/ffmpeg"
	hasBundled := func(p string) (string, error) {
		if p == bundled {
			return p, nil
		}
		return hasBoth(p)
	}
	if got := discoverFFmpegPath(darwinGOOS, bundled, hasBundled); got != bundled {
		t.Fatalf("darwin discoverFFmpegPath() with a bundled build = %q, want %q", got, bundled)
	}
	if got := discoverFFmpegPath("linux", bundled, hasBundled); got != siloFFmpegPath {
		t.Fatalf("linux discoverFFmpegPath() with a bundled path = %q, want %q", got, siloFFmpegPath)
	}

	onlyJellyfin := func(p string) (string, error) {
		if p == jellyfinFFmpegPath {
			return p, nil
		}
		return "", errors.New("not found")
	}
	if got := discoverFFmpegPath("linux", "", onlyJellyfin); got != jellyfinFFmpegPath {
		t.Fatalf("fallback discoverFFmpegPath() = %q, want %q", got, jellyfinFFmpegPath)
	}

	missing := func(string) (string, error) { return "", errors.New("not found") }
	discover := func() string { return siloFFmpegPath }
	if got := resolveFFmpegPath(siloFFmpegPath, missing, discover); got != siloFFmpegPath {
		t.Fatalf("resolveFFmpegPath(siloFFmpegPath) = %q, want %q", got, siloFFmpegPath)
	}
	if got := resolveFFmpegPath(jellyfinFFmpegPath, missing, discover); got != siloFFmpegPath {
		t.Fatalf("resolveFFmpegPath(jellyfinFFmpegPath) = %q, want %q", got, siloFFmpegPath)
	}
	if got := resolveFFmpegPath("/custom/bin/ffmpeg", missing, discover); got != "/custom/bin/ffmpeg" {
		t.Fatalf("resolveFFmpegPath(custom) = %q, want custom path preserved", got)
	}
}

func TestValidateToneMapOptsAcceptsSiloFilters(t *testing.T) {
	rev := tonemap.SourceRevision{MediaFileID: 1, FileSize: 100}
	cases := []struct {
		name    string
		mode    tonemap.Mode
		hwAccel string
		filter  string
		kind    tonemap.SourceKind
	}{
		{name: "software silo_tonemap dv", mode: tonemap.ModeSoftware, hwAccel: HWAccelNone, filter: tonemap.SoftwareFilterSilo, kind: tonemap.SourceDolbyVision},
		{name: "nvenc silo_tonemap_cuda full range", mode: tonemap.ModeHardware, hwAccel: transcodeHWNVENC, filter: tonemap.HardwareFilterSiloCUDA, kind: tonemap.SourcePQFullRange},
		{name: "qsv silo_tonemap_opencl pq", mode: tonemap.ModeHardware, hwAccel: transcodeHWQSV, filter: tonemap.HardwareFilterSiloOpenCL, kind: tonemap.SourcePQ},
		{name: "vaapi silo_tonemap_opencl hlg", mode: tonemap.ModeHardware, hwAccel: transcodeHWVAAPI, filter: tonemap.HardwareFilterSiloOpenCL, kind: tonemap.SourceHLG},
		{name: "vt silo_tonemap_vt dv", mode: tonemap.ModeHardware, hwAccel: transcodeHWVideoToolbox, filter: tonemap.HardwareFilterSiloVideoToolbox, kind: tonemap.SourceDolbyVision},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := TranscodeOpts{
				InputPath:             "/media/movie.mkv",
				TargetCodecVideo:      transcodeCodecH264,
				HWAccel:               tc.hwAccel,
				ToneMapPolicy:         tonemap.PolicyHardwareThenSoftware,
				ToneMapMode:           tc.mode,
				ToneMapSourceKind:     tc.kind,
				ToneMapFilter:         tc.filter,
				ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
				ToneMapSourceRevision: rev,
			}
			if err := validateToneMapOpts(opts); err != nil {
				t.Fatalf("validateToneMapOpts() = %v, want nil", err)
			}
		})
	}
}

func TestSiloFFmpegNVENCGraphs(t *testing.T) {
	enableSiloSubtitlesForTest(t)
	rev := tonemap.SourceRevision{MediaFileID: 1, FileSize: 100}

	t.Run("HDR silo_tonemap_cuda + silo_subtitles_cuda zero download", func(t *testing.T) {
		args := strings.Join(buildFFmpegArgs(TranscodeOpts{
			InputPath:               "/media/hdr.mkv",
			OutputDir:               t.TempDir(),
			TargetCodecVideo:        transcodeCodecH264,
			TargetResolution:        "720p",
			HWAccel:                 transcodeHWNVENC,
			SourceVideoCodec:        transcodeCodecHEVC,
			SourceVideoBitDepth:     10,
			SourceVideoWidth:        3840,
			SourceVideoHeight:       2160,
			ToneMapPolicy:           tonemap.PolicyHardwareOnly,
			ToneMapMode:             tonemap.ModeHardware,
			ToneMapSourceKind:       tonemap.SourcePQ,
			ToneMapFilter:           tonemap.HardwareFilterSiloCUDA,
			ToneMapRecipeVersion:    TransformationHDRToSDRToneMapRecipeVersionV3,
			ToneMapSourceRevision:   rev,
			SubtitleBurnIn:          true,
			SubtitleTrackIndex:      0,
			SubtitleCodec:           "subrip",
			subtitleFilterInputPath: "/tmp/track.mks",
			subtitleFilterFontsDir:  "/tmp/fonts",
		}), " ")
		if !strings.Contains(args, "silo_tonemap_cuda=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0:w=-2:h=720,silo_subtitles_cuda=filename='/tmp/track.mks':fontsdir='/tmp/fonts',sidedata=") {
			t.Fatalf("unexpected NVENC HDR+sub args: %s", args)
		}
		if strings.Contains(args, "hwdownload") || strings.Contains(args, "hwupload") {
			t.Fatalf("NVENC silo_tonemap_cuda + silo_subtitles_cuda should not roundtrip CPU: %s", args)
		}
	})

	t.Run("HDR silo_tonemap_cuda handles SDR DV base on GPU", func(t *testing.T) {
		args := strings.Join(buildFFmpegArgs(TranscodeOpts{
			InputPath:             "/media/dv82.mkv",
			OutputDir:             t.TempDir(),
			TargetCodecVideo:      transcodeCodecH264,
			TargetResolution:      "1080p",
			HWAccel:               transcodeHWNVENC,
			SourceVideoCodec:      transcodeCodecHEVC,
			SourceVideoBitDepth:   10,
			ToneMapPolicy:         tonemap.PolicyHardwareOnly,
			ToneMapMode:           tonemap.ModeHardware,
			ToneMapSourceKind:     tonemap.SourceSDRBT2020,
			ToneMapFilter:         tonemap.HardwareFilterSiloCUDA,
			ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
			ToneMapSourceRevision: rev,
			SubtitleTrackIndex:    -1,
		}), " ")
		if !strings.Contains(args, "silo_tonemap_cuda=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0:w=-2:h=1080") || strings.Contains(args, "hwdownload") {
			t.Fatalf("unexpected NVENC SDR DV base args: %s", args)
		}
	})

	t.Run("SDR silo_subtitles_cuda deinterlacing and fallback", func(t *testing.T) {
		base := TranscodeOpts{
			InputPath:               "/media/sdr.mkv",
			OutputDir:               t.TempDir(),
			TargetCodecVideo:        transcodeCodecH264,
			TargetResolution:        "720p",
			HWAccel:                 transcodeHWNVENC,
			SourceVideoCodec:        transcodeCodecH264,
			SourceVideoBitDepth:     8,
			SubtitleBurnIn:          true,
			SubtitleTrackIndex:      0,
			SubtitleCodec:           "ass",
			subtitleFilterInputPath: "/tmp/track.mks",
			subtitleFilterFontsDir:  "/tmp/fonts",
		}
		args := strings.Join(buildFFmpegArgs(base), " ")
		if !strings.Contains(args, cudaBWDIFDeinterlaceFilter+",scale_cuda=w=-2:h=720:format=nv12,silo_subtitles_cuda=filename='/tmp/track.mks':fontsdir='/tmp/fonts'") || strings.Contains(args, "hwdownload") {
			t.Fatalf("unexpected NVENC SDR GPU sub args: %s", args)
		}

		prevDeint := hardwareDeinterlaceFilter
		hardwareDeinterlaceFilter = func(context.Context, string, string, string, int) string { return "" }
		t.Cleanup(func() { hardwareDeinterlaceFilter = prevDeint })
		fallbackArgs := strings.Join(buildFFmpegArgs(base), " ")
		if strings.Contains(fallbackArgs, "silo_subtitles_cuda=") || !strings.Contains(fallbackArgs, cpuDeinterlaceFilter) || !strings.Contains(fallbackArgs, "subtitles=filename='/tmp/track.mks'") {
			t.Fatalf("expected CPU bwdif + subtitles fallback: %s", fallbackArgs)
		}
	})
}

func TestSDRTextSubtitleScaleAndComposite(t *testing.T) {
	withSDRCapabilitySeams(t, func() {
		siloScaleCUDASupported = func(context.Context, string) bool { return true }
	})
	enableSiloSubtitlesForTest(t)
	opts := nvencSDRBaseOpts()
	opts.SourceVideoCodec, opts.SourceVideoProfile, opts.SourceVideoBitDepth = transcodeCodecHEVC, "Main 10", 10
	opts.SourceVideoWidth, opts.SourceVideoHeight = 3842, 2160
	opts.SubtitleBurnIn, opts.SubtitleCodec = true, "ass"
	opts.HWDevice = "1"

	// The older Silo filters round w=-2 up to 1282 for this input. The
	// compositor must see the planned 1280 pixels before the final pin.
	const cuda = "silo_scale_cuda=w=1280:h=720:algo=lanczos:format=nv12,"
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
		[]string{cuda + "silo_subtitles_cuda="}, []string{"hwdownload"})

	// Keep the stock scaler for profiles which can expose 4:2:2 or 4:4:4
	// decode surfaces, and when the profile is unknown.
	for _, profile := range []string{"Rext", "Main 4:2:2 10", "Main 4:4:4", ""} {
		other := opts
		other.SourceVideoProfile = profile
		assertTokens(t, strings.Join(buildFFmpegArgs(other), " "),
			[]string{"scale_cuda=w=-2:h=720:format=nv12,silo_subtitles_cuda="}, []string{"silo_scale_cuda="})
	}

	// The CPU compositor downloads only the scaled frame, then uploads
	// it to the same device used by the decoder.
	opts.gpuCompositeFailed = true
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
		[]string{"-init_hw_device cuda=cu:1", "-filter_hw_device cu", "-hwaccel_device cu", cuda + "hwdownload,format=nv12,subtitles=", "format=nv12,hwupload"},
		[]string{"silo_subtitles_cuda=", "hwupload_cuda"})

	opts.SourceVideoWidth = 1921
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
		[]string{"hwdownload,format=p010le,", "scale=-2:720,subtitles="}, []string{"silo_scale_cuda="})
}

func TestSubtitleScalerFailureRetriesOnlyTheScaler(t *testing.T) {
	for _, tc := range []struct {
		hw, stderr, want, forbid string
	}{
		{transcodeHWNVENC, "[Parsed_silo_scale_cuda_0 @ 0x1] unsupported input sw format yuv444p", "scale_cuda=w=-2:h=720:format=nv12,silo_subtitles_cuda=", "silo_scale_cuda="},
		{transcodeHWNVENC, "[Parsed_hwdownload_1 @ 0x1] Failed to download frame: -5.", "hwdownload,format=p010le,", "silo_scale_cuda="},
		{transcodeHWQSV, "[Parsed_scale_vaapi_0 @ 0x1] Failed to configure output pad on Parsed_scale_vaapi_0", "hwdownload,format=p010le,", "opencl"},
		{transcodeHWQSV, "silo_scale_opencl: alloc horiz_y_img failed: -61", "hwdownload,format=p010le,", "opencl"},
		{transcodeHWQSV, "Failed to set value 'opencl=ocl@va' for option 'init_hw_device'", "hwdownload,format=p010le,", "opencl"},
		{transcodeHWQSV, "[Parsed_hwmap_1 @ 0x1] Failed to map frame: -5.", "hwdownload,format=p010le,", "opencl"},
		{transcodeHWQSV, "[Parsed_hwdownload_3 @ 0x1] Failed to download frame: -5.", "hwdownload,format=p010le,", "opencl"},
	} {
		t.Run(tc.hw, func(t *testing.T) {
			opts := nvencSDRBaseOpts()
			opts.HWAccel = tc.hw
			opts.SourceVideoCodec, opts.SourceVideoProfile, opts.SourceVideoBitDepth = transcodeCodecHEVC, "Main 10", 10
			opts.SourceVideoWidth, opts.SourceVideoHeight = 3840, 2160
			opts.SubtitleBurnIn, opts.SubtitleCodec = true, "ass"
			opts.gpuTextSubtitleState = gpuTextSubtitleEnabled
			if tc.hw == transcodeHWNVENC && strings.Contains(tc.stderr, "hwdownload") {
				opts.gpuTextSubtitleState = gpuTextSubtitleDisabled
			}
			opts.sdrCaps = sdrCapabilityState{siloScaleCUDA: sdrCapYes, qsvSubtitleScale: sdrCapYes, qsvVME: sdrCapNo}
			cause := classifyGenerationFailure(errors.New("exit status 1"), opts, tc.stderr)
			stock := opts
			stock.sdrCaps = sdrCapabilityState{}
			if gpuSubtitleScaleFailure(stock, tc.stderr) {
				t.Fatal("an inactive scaler must not trigger a retry")
			}
			explicit := NewSoftwareDecodeRetryPipeline(opts, cause)
			auto := NewResolvedAutoTranscodePipelineForTest(opts)
			if !explicit.Enabled() || !auto.RetryOnCPUComposite(cause) || auto.RetryOnCPUComposite(cause) {
				t.Fatal("both pipelines must retry a failed scaler once")
			}
			for _, retry := range []TranscodeOpts{explicit.Current(), auto.Current()} {
				if retry.SoftwareVideoDecode || retry.HWAccel != tc.hw || retry.gpuCompositeFailed {
					t.Fatalf("retry changed decoder, encoder or compositor: %+v", retry)
				}
				assertTokens(t, strings.Join(buildFFmpegArgs(retry), " "), []string{tc.want}, []string{tc.forbid})
			}
		})
	}
}

func TestSiloFFmpegVideoToolboxGraphs(t *testing.T) {
	enableSiloSubtitlesForTest(t)
	rev := tonemap.SourceRevision{MediaFileID: 1, FileSize: 100}
	vtFFmpeg := videoToolboxTestFFmpeg(t)

	t.Run("HDR silo_tonemap_vt zero download, softwareEncode, and silo_subtitles_vt", func(t *testing.T) {
		base := TranscodeOpts{
			FFmpegPath:            vtFFmpeg,
			InputPath:             "/media/hdr.mkv",
			OutputDir:             t.TempDir(),
			TargetCodecVideo:      transcodeCodecH264,
			TargetResolution:      "720p",
			HWAccel:               transcodeHWVideoToolbox,
			SourceVideoCodec:      transcodeCodecHEVC,
			SourceVideoProfile:    "Main 10",
			SourceVideoBitDepth:   10,
			ToneMapPolicy:         tonemap.PolicyHardwareOnly,
			ToneMapMode:           tonemap.ModeHardware,
			ToneMapSourceKind:     tonemap.SourcePQ,
			ToneMapFilter:         tonemap.HardwareFilterSiloVideoToolbox,
			ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
			ToneMapSourceRevision: rev,
			SubtitleTrackIndex:    -1,
		}
		args := strings.Join(buildFFmpegArgs(base), " ")
		if !strings.Contains(args, "-hwaccel_output_format videotoolbox_vld") ||
			!strings.Contains(args, "silo_tonemap_vt=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0:w=-2:h=720,sidedata=") ||
			strings.Contains(args, "hwdownload") {
			t.Fatalf("unexpected VT silo_tonemap_vt args: %s", args)
		}

		swEnc := base
		swEnc.softwareEncode = true
		if swArgs := strings.Join(buildFFmpegArgs(swEnc), " "); !strings.Contains(swArgs, ",hwdownload,format=nv12") {
			t.Fatalf("VT silo_tonemap_vt softwareEncode must append hwdownload,format=nv12: %s", swArgs)
		}

		subOpts := base
		subOpts.SubtitleBurnIn = true
		subOpts.SubtitleTrackIndex = 0
		subOpts.SubtitleCodec = "subrip"
		subOpts.subtitleFilterInputPath = "/tmp/track.mks"
		subOpts.subtitleFilterFontsDir = "/tmp/fonts"
		subArgs := strings.Join(buildFFmpegArgs(subOpts), " ")
		if !strings.Contains(subArgs, "silo_tonemap_vt=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0:w=-2:h=720,silo_subtitles_vt=filename='/tmp/track.mks':fontsdir='/tmp/fonts',sidedata=") ||
			strings.Contains(subArgs, "hwdownload") {
			t.Fatalf("unexpected VT HDR+silo_subtitles_vt args: %s", subArgs)
		}
	})

	t.Run("SDR progressive 8-bit silo_subtitles_vt vs interlaced and 10-bit", func(t *testing.T) {
		prog := TranscodeOpts{
			FFmpegPath:              vtFFmpeg,
			InputPath:               "/media/sdr8.mkv",
			OutputDir:               t.TempDir(),
			TargetCodecVideo:        transcodeCodecH264,
			TargetResolution:        "720p",
			HWAccel:                 transcodeHWVideoToolbox,
			SourceVideoCodec:        transcodeCodecH264,
			SourceVideoBitDepth:     8,
			SourceVideoProgressive:  true,
			SubtitleBurnIn:          true,
			SubtitleTrackIndex:      0,
			SubtitleCodec:           "subrip",
			subtitleFilterInputPath: "/tmp/track.mks",
			subtitleFilterFontsDir:  "/tmp/fonts",
		}
		args := strings.Join(buildFFmpegArgs(prog), " ")
		if !strings.Contains(args, "-hwaccel_output_format videotoolbox_vld") ||
			!strings.Contains(args, "-vf scale_vt=w=-2:h=720,silo_subtitles_vt=filename='/tmp/track.mks':fontsdir='/tmp/fonts'") ||
			strings.Contains(args, "-pix_fmt yuv420p") || strings.Contains(args, "bwdif") {
			t.Fatalf("unexpected VT SDR progressive 8-bit args: %s", args)
		}

		for _, tc := range []struct {
			name      string
			wantBWDIF bool
			mutate    func(*TranscodeOpts)
		}{
			{name: "interlaced", wantBWDIF: true, mutate: func(o *TranscodeOpts) { o.SourceVideoProgressive = false }},
			{name: "10-bit", wantBWDIF: false, mutate: func(o *TranscodeOpts) { o.SourceVideoBitDepth = 10 }},
		} {
			o := prog
			tc.mutate(&o)
			got := strings.Join(buildFFmpegArgs(o), " ")
			if strings.Contains(got, "silo_subtitles_vt") || strings.Contains(got, "videotoolbox_vld") ||
				!strings.Contains(got, "subtitles=filename='/tmp/track.mks'") ||
				strings.Contains(got, cpuDeinterlaceFilter) != tc.wantBWDIF {
				t.Fatalf("%s unexpected CPU subtitle fallback (wantBWDIF=%v): %s", tc.name, tc.wantBWDIF, got)
			}
		}
	})
}

func TestSiloFFmpegSoftwareQSVAndRetryGraphs(t *testing.T) {
	enableSiloSubtitlesForTest(t)
	rev := tonemap.SourceRevision{MediaFileID: 1, FileSize: 100}

	swArgs := strings.Join(buildFFmpegArgs(TranscodeOpts{
		InputPath:             "/media/hdr.mkv",
		OutputDir:             t.TempDir(),
		TargetCodecVideo:      transcodeCodecH264,
		TargetResolution:      "720p",
		HWAccel:               HWAccelNone,
		ToneMapPolicy:         tonemap.PolicySoftwareOnly,
		ToneMapMode:           tonemap.ModeSoftware,
		ToneMapSourceKind:     tonemap.SourcePQ,
		ToneMapFilter:         tonemap.SoftwareFilterSilo,
		ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: rev,
		SubtitleTrackIndex:    -1,
	}), " ")
	if !strings.Contains(swArgs, "silo_tonemap=tonemap=bt2390:format=yuv420p:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0:w=-2:h=720,sidedata=") || strings.Contains(swArgs, "zscale=") {
		t.Fatalf("unexpected software silo_tonemap args: %s", swArgs)
	}

	qsvArgs := strings.Join(buildFFmpegArgs(TranscodeOpts{
		InputPath:             "/media/hdr.mkv",
		OutputDir:             t.TempDir(),
		TargetCodecVideo:      transcodeCodecH264,
		TargetResolution:      "720p",
		HWAccel:               transcodeHWQSV,
		HWDevice:              "/dev/dri/renderD128",
		ToneMapPolicy:         tonemap.PolicyHardwareOnly,
		ToneMapMode:           tonemap.ModeHardware,
		ToneMapSourceKind:     tonemap.SourcePQ,
		ToneMapFilter:         tonemap.HardwareFilterSiloOpenCL,
		ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: rev,
		SubtitleTrackIndex:    -1,
	}), " ")
	if !strings.Contains(qsvArgs, "-init_hw_device opencl=ocl@va") ||
		!strings.Contains(qsvArgs, "scale_vaapi=format=p010,hwmap=derive_device=opencl:mode=read,silo_tonemap_opencl=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0:w=-2:h=720,hwmap=derive_device=vaapi") {
		t.Fatalf("unexpected QSV silo_tonemap_opencl args: %s", qsvArgs)
	}

	failed := TranscodeOpts{
		InputPath:            "/media/hdr.mkv",
		TargetCodecVideo:     transcodeCodecH264,
		HWAccel:              transcodeHWNVENC,
		SubtitleBurnIn:       true,
		SubtitleTrackIndex:   0,
		SubtitleCodec:        "subrip",
		gpuTextSubtitleState: gpuTextSubtitleEnabled,
	}
	setupStderr := "[Parsed_silo_subtitles_cuda_1 @ 0x1] Unable to open subtitle input '/tmp/sub.mks'\nError initializing a simple filtergraph\n"
	err := classifyGenerationFailure(errors.New("exit status 1"), failed, setupStderr)
	if !errors.Is(err, ErrGPUCompositeFailed) {
		t.Fatalf("classifyGenerationFailure() = %v, want ErrGPUCompositeFailed", err)
	}
	pipeline := NewSoftwareDecodeRetryPipeline(failed, err)
	if !pipeline.Enabled() || !pipeline.Current().gpuCompositeFailed || pipeline.Current().SoftwareVideoDecode {
		t.Fatalf("retry pipeline = enabled:%t opts:%+v, want GPU decode with gpuCompositeFailed=true", pipeline.Enabled(), pipeline.Current())
	}

	// Unrelated silo_tonemap_vt failures—including shared Metal texture-cache
	// diagnostics—must not trigger a wasted CPU-subtitle retry when
	// silo_subtitles_vt is active.
	vtFailed := TranscodeOpts{
		InputPath:              "/media/hdr.mkv",
		TargetCodecVideo:       transcodeCodecH264,
		HWAccel:                transcodeHWVideoToolbox,
		SourceVideoProgressive: true,
		SourceVideoBitDepth:    8,
		SubtitleBurnIn:         true,
		SubtitleTrackIndex:     0,
		SubtitleCodec:          "ass",
		gpuTextSubtitleState:   gpuTextSubtitleEnabled,
	}
	for _, unrelatedStderr := range []string{
		"[Parsed_silo_tonemap_vt_0 @ 0x1] Failed to create Metal device\nError initializing a simple filtergraph\n",
		"[Parsed_silo_tonemap_vt_0 @ 0x1] Failed to create CVMetalTextureCache: -6661\n",
		"[Parsed_silo_tonemap_vt_0 @ 0x1] CVMetalTextureCacheCreateTextureFromImage failed (plane 0): -6661\n",
	} {
		if errors.Is(classifyGenerationFailure(errors.New("exit status 1"), vtFailed, unrelatedStderr), ErrGPUCompositeFailed) {
			t.Fatalf("unrelated silo_tonemap_vt failure %q was misclassified as ErrGPUCompositeFailed", unrelatedStderr)
		}
	}

	// Runtime frame-processing failures from silo_subtitles_vt and
	// silo_subtitles_cuda (Metal texture wrap, nil/failed command buffer, or
	// subtitle safety limits after graph setup succeeded) must classify as
	// ErrGPUCompositeFailed so startup retries and mid-stream restarts fall back
	// to CPU libass subtitles.
	for _, runtimeStderr := range []string{
		"[Parsed_silo_subtitles_vt_1 @ 0x1] CVMetalTextureCacheCreateTextureFromImage failed (plane 0): -6661\n",
		"[Parsed_silo_subtitles_vt_1 @ 0x1] silo_subtitles_vt failed to create Metal command buffer\n",
		"[Parsed_silo_subtitles_vt_1 @ 0x1] silo_subtitles_vt Metal command buffer failed: GPU hang\n",
		"[Parsed_silo_subtitles_cuda_1 @ 0x1] Subtitle rect count exceeds safety limit (4096)\n",
	} {
		opts := vtFailed
		if strings.Contains(runtimeStderr, "silo_subtitles_cuda") {
			opts = failed
		}
		if !errors.Is(classifyGenerationFailure(errors.New("exit status 1"), opts, runtimeStderr), ErrGPUCompositeFailed) {
			t.Fatalf("runtime subtitle failure %q was not classified as ErrGPUCompositeFailed", runtimeStderr)
		}
	}
}

func TestMonitorLocalTranscodeExitRestartsFailedVTGPUCompositeOnCPU(t *testing.T) {
	setupHWAccelTest(t)
	currentGOOS = darwinGOOS
	synctest.Test(t, func(t *testing.T) {
		const sessionID = "vt-sub-runtime-fallback"
		dir := t.TempDir()
		argsPath := filepath.Join(dir, "restart-args")
		ffmpegPath := filepath.Join(dir, "ffmpeg")
		script := "#!/bin/sh\n" +
			"case \"$*\" in\n" +
			"  *-hwaccels*) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0 ;;\n" +
			"  *-encoders*) printf ' V..... h264_videotoolbox\\n'; exit 0 ;;\n" +
			"  *'-f null'*) exit 0 ;;\n" +
			"esac\n" +
			"printf '%s\\n' \"$@\" > \"" + argsPath + "\"\n"
		if err := os.WriteFile(ffmpegPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		close(exited)
		stderr := newBoundedTailBuffer(0)
		_, _ = stderr.Write([]byte("[Parsed_silo_subtitles_vt_1 @ 0x1] CVMetalTextureCacheCreateTextureFromImage failed (plane 0): -6661\n[vf#0:0 @ 0x2] Error while filtering: Unknown error occurred\n"))
		s := &TranscodeSession{
			outputDir: dir, done: exited, waitErr: errors.New("exit status 1"), stderr: stderr,
			lastRequestedSegment: 5,
			opts: TranscodeOpts{
				InputPath: "/nonexistent/input.mkv", OutputDir: dir, SessionID: sessionID,
				SourceVideoCodec: "h264", SourceVideoProgressive: true, SourceVideoBitDepth: 8,
				TargetCodecVideo: transcodeCodecH264, TargetCodecAudio: "aac", SegmentDuration: 2,
				TargetResolution: "720p", FFmpegPath: ffmpegPath, HWAccel: transcodeHWVideoToolbox,
				SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "ass",
				subtitleFilterInputPath: "/tmp/track.mks",
				gpuTextSubtitleState:    gpuTextSubtitleEnabled,
			},
		}
		m := NewTranscodeManager()
		m.RegisterTranscodeSession(sessionID, s)
		m.MonitorLocalTranscodeExit(sessionID, s)
		time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances virtual time past the monitor's two-second delay
		synctest.Wait()

		if m.GetTranscodeSession(sessionID) != s {
			t.Fatal("the exit monitor dropped a VT session it could restart with CPU subtitles")
		}
		args, err := os.ReadFile(argsPath)
		if err != nil {
			t.Fatalf("the exit monitor did not restart the VT session: %v", err)
		}
		restart := "\n" + string(args)
		if strings.Contains(restart, "silo_subtitles_vt") {
			t.Fatalf("the restart repeated silo_subtitles_vt after a Metal frame failure:\n%s", restart)
		}
		if !strings.Contains(restart, "subtitles=filename='/tmp/track.mks'") || !strings.Contains(restart, "\nh264_videotoolbox\n") {
			t.Fatalf("the restart did not switch to CPU subtitles with h264_videotoolbox:\n%s", restart)
		}
	})
}

// A caption that never reaches the picture, or a graph the build rejects, must
// keep CPU captions without repeating the check on every start, yet recover
// without a restart. A timeout may only have met a busy GPU and is tried sooner.
func TestSiloSubtitlesOpenCLProbeChecksThePicture(t *testing.T) {
	const device = "/dev/dri/renderD130"
	frame := func(avg, brightest string) string {
		return "printf 'lavfi.signalstats.YAVG=" + avg + "\\nlavfi.signalstats.YMAX=" + brightest + "\\n'"
	}
	for _, tc := range []struct {
		name, result string
		want         bool
		probes       int
	}{
		{"caption drawn", frame("29.7", "235"), true, 1},
		{"caption lost", frame("16", "16"), false, 2},
		{"corrupt picture", frame("180", "235"), false, 2},
		{"graph rejected", "echo 'Function not implemented' >&2; exit 218", false, 2},
		{"no statistics", "exit 0", false, 3},
		{"killed", "kill -9 $$", false, 3},
		{"timed out", "exec sleep 5", false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupHWAccelTest(t)
			dir := t.TempDir()
			ffmpeg, calls := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "calls")
			script := "#!/bin/sh\ncase \"$*\" in\n" +
				"  *-filters*) printf ' .S. silo_subtitles_opencl V->V\\n' ;;\n" +
				"  *silo_subtitles_opencl*hwdownload*signalstats*file=-*) echo x >> '" + calls + "'; " + tc.result + " ;;\nesac\n"
			if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			// Now, a minute later, and after the longer delay.
			for _, wait := range []time.Duration{time.Minute, 10 * time.Minute, 0} {
				if got := supportsSiloSubtitlesOpenCL(t.Context(), ffmpeg, device); got != tc.want {
					t.Fatalf("GPU captions available = %v, want %v", got, tc.want)
				}
				later := hwProbeNow().Add(wait)
				hwProbeNow = func() time.Time { return later }
			}
			log, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(log), "x"); got != tc.probes {
				t.Errorf("checked the GPU %d times, want %d", got, tc.probes)
			}
		})
	}
}

func TestSiloSubtitlesProbeChecksExactListingAndSmoke(t *testing.T) {
	setupHWAccelTest(t)
	dir := t.TempDir()
	ffmpeg := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *-filters*) printf ' .S. silo_subtitles_cuda V->V\\n .S. silo_subtitles_opencl V->V\\n .S. silo_subtitles_vt V->V\\n .S. scale_vt V->V\\n' ;;\n" +
		"  *silo_subtitles_cuda*) exit 0 ;;\n" +
		"  *-abort_on\\ partial_hls*silo_subtitles_opencl*) printf 'lavfi.signalstats.YAVG=29.7\\nlavfi.signalstats.YMAX=235\\n' ;;\n" +
		"  *silo_subtitles_vt*) exit 0 ;;\n" +
		"  *) exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if !supportsSiloSubtitlesCUDA(t.Context(), ffmpeg, "0") {
		t.Fatal("supportsSiloSubtitlesCUDA() = false, want true")
	}
	if !supportsSiloSubtitlesVT(t.Context(), ffmpeg) {
		t.Fatal("supportsSiloSubtitlesVT() = false, want true")
	}

	const device = "/dev/dri/renderD130"
	if !supportsSiloSubtitlesOpenCL(t.Context(), ffmpeg, device) {
		t.Fatal("the working OpenCL compositor was unavailable")
	}
	// A cropped film may arrive as a taller VAAPI surface with a top
	// offset. The caption path and its CPU fallback need the same frame.
	film := TranscodeOpts{
		InputPath: "/video.mkv", OutputDir: dir, FFmpegPath: ffmpeg, HWAccel: transcodeHWQSV, HWDevice: device,
		SourceVideoCodec: transcodeCodecHEVC, SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10, SourceVideoProgressive: true, SourceVideoWidth: 3840, SourceVideoHeight: 1600,
		TargetCodecVideo: transcodeCodecHEVC, TargetResolution: "1600p", TargetBitrateKbps: 20000,
		ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterSiloOpenCL,
		SubtitleBurnIn: true, SubtitleCodec: "ass",
	}
	previous := isArcA310
	t.Cleanup(func() { isArcA310 = previous })
	graph := func(arc bool) string {
		isArcA310 = func(string) bool { return arc }
		opts, err := resolveGPUTextSubtitleContext(t.Context(), film)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(buildFFmpegArgs(opts), " ")
	}
	const frame = "scale_vaapi=w=3840:h=1600"
	assertTokens(t, graph(true), []string{frame, "-noautoscale", "-abort_on partial_hls", "silo_subtitles_opencl="}, []string{"hwdownload"})
	assertTokens(t, graph(false), []string{frame, "-noautoscale", "hwdownload,format=nv12,subtitles="}, []string{"silo_subtitles_opencl="})
	film.TargetResolution = "800p"
	assertTokens(t, graph(true), []string{"setdar=sar*3840/1600:max=100000," + frame, "w=-2:h=800", "hwdownload,format=nv12,subtitles=", "-async_depth 1"}, []string{"silo_subtitles_opencl=", "-abort_on partial_hls"})
	film.TargetResolution = "2160p"
	assertTokens(t, graph(true), []string{"hwdownload,format=nv12,subtitles="}, []string{frame, "-noautoscale", "silo_subtitles_opencl="})

	// The first reservation is this request. A second request cannot
	// reuse this cached success while a peer owns the same GPU.
	t.Cleanup(countHWDeviceWorkload(device))
	t.Cleanup(countHWDeviceWorkload(device))
	if supportsSiloSubtitlesOpenCL(t.Context(), ffmpeg, device) {
		t.Fatal("selected concurrent OpenCL subtitle transfers")
	}

	jellyfin := filepath.Join(dir, "jellyfin-ffmpeg")
	jellyScript := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *-filters*) printf ' .S. subtitles V->V\\n .S. scale_vt V->V\\n' ;;\n" +
		"  *) exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(jellyfin, []byte(jellyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if supportsSiloSubtitlesCUDA(t.Context(), jellyfin, "0") {
		t.Fatal("supportsSiloSubtitlesCUDA(jellyfin) = true, want false")
	}
	if supportsSiloSubtitlesVT(t.Context(), jellyfin) {
		t.Fatal("supportsSiloSubtitlesVT(jellyfin) = true, want false")
	}
}

func TestSiloFFmpegFusedDolbyVisionGraphs(t *testing.T) {
	rev := tonemap.SourceRevision{MediaFileID: 1, FileSize: 100}

	swDVArgs := strings.Join(buildFFmpegArgs(TranscodeOpts{
		InputPath:             "/media/dv.mkv",
		OutputDir:             t.TempDir(),
		TargetCodecVideo:      transcodeCodecH264,
		TargetResolution:      "720p",
		HWAccel:               HWAccelNone,
		ToneMapPolicy:         tonemap.PolicySoftwareOnly,
		ToneMapMode:           tonemap.ModeSoftware,
		ToneMapSourceKind:     tonemap.SourceDolbyVision,
		ToneMapFilter:         tonemap.SoftwareFilterSilo,
		ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: rev,
		SubtitleTrackIndex:    -1,
	}), " ")
	if !strings.Contains(swDVArgs, "silo_tonemap=tonemap=bt2390:format=yuv420p:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=1:w=-2:h=720,sidedata=") || strings.Contains(swDVArgs, ",scale=") {
		t.Fatalf("unexpected software DV silo_tonemap args: %s", swDVArgs)
	}

	qsvDVSubArgs := strings.Join(buildFFmpegArgs(TranscodeOpts{
		InputPath:               "/media/dv.mkv",
		OutputDir:               t.TempDir(),
		TargetCodecVideo:        transcodeCodecH264,
		TargetResolution:        "720p",
		HWAccel:                 transcodeHWQSV,
		HWDevice:                "/dev/dri/renderD128",
		ToneMapPolicy:           tonemap.PolicyHardwareOnly,
		ToneMapMode:             tonemap.ModeHardware,
		ToneMapSourceKind:       tonemap.SourceDolbyVision,
		ToneMapFilter:           tonemap.HardwareFilterSiloOpenCL,
		ToneMapRecipeVersion:    TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision:   rev,
		SubtitleBurnIn:          true,
		SubtitleTrackIndex:      0,
		SubtitleCodec:           "subrip",
		subtitleFilterInputPath: "/tmp/track.mks",
		subtitleFilterFontsDir:  "/tmp/fonts",
	}), " ")
	if !strings.Contains(qsvDVSubArgs, "scale_vaapi=format=p010,hwmap=derive_device=opencl:mode=read,silo_tonemap_opencl=tonemap=bt2390:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=1:w=-2:h=720,hwmap=derive_device=vaapi") ||
		strings.Contains(qsvDVSubArgs, "scale_opencl=") {
		t.Fatalf("unexpected QSV DV subtitle silo_tonemap_opencl args: %s", qsvDVSubArgs)
	}
}

// A device can reject the writable surface only at the requested output size.
// Retry that generation with the same GPU tone map and encoder but CPU text.
func TestQSVOpenCLSubtitleRetry(t *testing.T) {
	opts := TranscodeOpts{
		InputPath: "/video.mkv", OutputDir: t.TempDir(), HWAccel: transcodeHWQSV, HWDevice: "/dev/dri/renderD130",
		SourceVideoCodec: transcodeCodecHEVC, SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
		SourceVideoWidth: 3840, SourceVideoHeight: 2160, SourceVideoProgressive: true,
		TargetCodecVideo: transcodeCodecHEVC, TargetResolution: "2160p", TargetBitrateKbps: 20000,
		ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterSiloOpenCL,
		SubtitleBurnIn: true, SubtitleCodec: "ass", gpuTextSubtitleState: gpuTextSubtitleEnabled,
	}
	graph := func(o TranscodeOpts) string { return strings.Join(buildFFmpegArgs(o), " ") }
	assertTokens(t, graph(opts), []string{"-abort_on partial_hls", "silo_subtitles_opencl=", "hwmap@silo_subtitle_output=derive_device=vaapi:mode=read+write:reverse=1"}, []string{"hwdownload"})
	// The input map also runs without subtitles. Only the compositor and
	// its writable return map can be fixed by changing subtitle rendering.
	for diagnostic, want := range map[string]bool{
		"[Parsed_hwmap_2 @ 0x1] Failed to map frame":             false,
		"[hwmap@silo_subtitle_output @ 0x1] Failed to map frame": true,
	} {
		if got := errors.Is(classifyGenerationFailure(errors.New("exit"), opts, diagnostic), ErrGPUCompositeFailed); got != want {
			t.Errorf("compositor failure for %q = %t, want %t", diagnostic, got, want)
		}
	}
	diagnostic := "[Parsed_silo_subtitles_opencl_4 @ 0x1] Cannot composite OpenCL subtitles\n" + ffmpegFilterSetupFailure
	session := &TranscodeSession{opts: opts, waitErr: errors.New("exit"), stderr: newBoundedTailBuffer(stderrTailMaxBytes)}
	_, _ = session.stderr.Write([]byte(diagnostic))
	if !session.gpuCompositeFailedLocked() || session.gpuDecodeFailedFilterSetupLocked() {
		t.Error("a late cue failure would also disable hardware decoding")
	}
	err := classifyGenerationFailure(session.waitErr, opts, diagnostic)
	configured := opts
	configured.HWDevice = "/dev/dri/renderD129," + opts.HWDevice
	retry := session.DecodeRetryPipeline(configured, err)
	if retry.Current().HWDevice != opts.HWDevice {
		t.Error("the CPU subtitle retry left the device that decoded the input")
	}
	node, rebuilt := opts, opts
	node.ExecutionMode = "transcode_node"
	rebuilt.Reconstructed = true
	if qsvGPUTextSubtitleActive(node) || qsvGPUTextSubtitleActive(rebuilt) {
		t.Error("a start without local exit monitoring used GPU text")
	}
	if !retry.Enabled() || retry.RetryOnCPUComposite(err) {
		t.Fatal("expected exactly one CPU subtitle retry")
	}
	assertTokens(t, graph(retry.Current()),
		[]string{"silo_tonemap_opencl=", "hwdownload,format=nv12,subtitles=", "hevc_qsv"},
		[]string{"silo_subtitles_opencl=", "-abort_on partial_hls"})
	downscale := opts
	downscale.TargetResolution = "720p"
	assertTokens(t, graph(downscale), []string{"hwdownload,format=nv12,subtitles="}, []string{"silo_subtitles_opencl="})
	opts.ToneMapSourceKind = tonemap.SourceSDRBT709
	assertTokens(t, graph(opts), []string{"hwdownload,format=nv12,subtitles="}, []string{"silo_subtitles_opencl="})
}
