package playback

import (
	"context"
	"errors"
	"strings"
	"testing"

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

func TestSubtitleScalerFailureRetriesOnlyTheScaler(t *testing.T) {
	for _, tc := range []struct {
		hw, stderr, want, forbid string
	}{
		{transcodeHWNVENC, "[Parsed_silo_scale_cuda_0 @ 0x1] unsupported input sw format yuv444p", "scale_cuda=w=-2:h=720:format=nv12,silo_subtitles_cuda=", "silo_scale_cuda="},
		{transcodeHWNVENC, "[Parsed_hwdownload_1 @ 0x1] Failed to download frame: -5.", "hwdownload,format=p010le,", "silo_scale_cuda="},
		{transcodeHWQSV, "[Parsed_scale_vaapi_0 @ 0x1] Failed to configure output pad on Parsed_scale_vaapi_0", "hwdownload,format=p010le,", "opencl"},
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
