package playback

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediacontainer"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestActivityOutputContainerMatchesFFmpeg(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts TranscodeOpts
		want string
	}{
		{"hevc-copy", TranscodeOpts{TargetCodecVideo: "copy", SourceVideoCodec: "hevc"}, "fmp4"},
		{"forced-ts", TranscodeOpts{TargetCodecVideo: "copy", SourceVideoCodec: "hevc", CopyVideoMPEGTS: true}, "mpegts"},
		{"mpeg2-copy", TranscodeOpts{TargetCodecVideo: "copy", SourceVideoCodec: "mpeg2video"}, "mpegts"},
		{"video-encode", TranscodeOpts{TargetCodecVideo: "h264", SourceVideoCodec: "hevc"}, "mpegts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HLSOutputContainer(tc.opts); got != tc.want {
				t.Fatalf("output container = %q, want %q", got, tc.want)
			}
			args := strings.Join(buildFFmpegArgs(tc.opts), " ")
			if !strings.Contains(args, "-hls_segment_type "+tc.want) {
				t.Fatal("activity format does not match the FFmpeg muxer")
			}
			// Segments are served by extension. Hosts with shared-mime-info
			// would otherwise label .ts as Qt Linguist text.
			wantMIME := map[string]string{OutputContainerFMP4: "video/mp4", OutputContainerMPEGTS: mimeVideoMPEGTS}[tc.want]
			if got := mime.TypeByExtension(hlsSegmentExtension(tc.opts)); got != wantMIME {
				t.Fatalf("segment content type = %q, want %q", got, wantMIME)
			}
		})
	}
}

// TestToneMapFFmpegGraphsCoverSupportedExecutors verifies each executor emits its required graph.
func TestToneMapFFmpegGraphsCoverSupportedExecutors(t *testing.T) {
	tests := []struct {
		name       string
		mode       tonemap.Mode
		hwAccel    string
		filter     string
		sourceKind tonemap.SourceKind
		want       []string
	}{
		{name: "software PQ", mode: tonemap.ModeSoftware, hwAccel: "none", filter: "tonemapx", sourceKind: tonemap.SourcePQ, want: []string{"tonemapx=tonemap=bt2390", "color_trc=smpte2084", "libx264"}},
		{name: "software HLG fallback", mode: tonemap.ModeSoftware, hwAccel: "none", filter: "tonemap", sourceKind: tonemap.SourceHLG, want: []string{"tonemap=hable", "color_trc=arib-std-b67", "libx264"}},
		{name: "QSV", mode: tonemap.ModeHardware, hwAccel: "qsv", filter: "tonemap_opencl", sourceKind: tonemap.SourcePQ, want: []string{"-init_hw_device opencl=ocl@va", "tonemap_opencl", "hwmap=derive_device=qsv:mode=read+write", "h264_qsv"}},
		{name: "VAAPI", mode: tonemap.ModeHardware, hwAccel: "vaapi", filter: "tonemap_vaapi", sourceKind: tonemap.SourceHLG, want: []string{"tonemap_vaapi", "scale_vaapi", "h264_vaapi"}},
		{name: "NVENC", mode: tonemap.ModeHardware, hwAccel: "nvenc", filter: "tonemap_cuda", sourceKind: tonemap.SourcePQ, want: []string{"color_trc=smpte2084", "tonemap_cuda", "scale_cuda", "h264_nvenc"}},
		{name: "VideoToolbox", mode: tonemap.ModeHardware, hwAccel: "videotoolbox", filter: "scale_vt", sourceKind: tonemap.SourcePQ, want: []string{"-hwaccel videotoolbox", "-hwaccel_output_format videotoolbox_vld", "scale_vt=w=-2:h=1080", "hwdownload,format=p010le,format=nv12", "h264_videotoolbox"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := buildFFmpegArgs(TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: t.TempDir(), TargetCodecVideo: "h264", TargetCodecAudio: "aac",
				FFmpegPath:       videoToolboxTestFFmpegFor(t, tt.hwAccel),
				SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
				TargetResolution: "1080p", HWAccel: tt.hwAccel, ToneMapPolicy: tonemap.PolicyHardwareThenSoftware,
				ToneMapMode: tt.mode, ToneMapSourceKind: tt.sourceKind, ToneMapFilter: tt.filter,
				ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			})
			joined := strings.Join(args, " ")
			for _, token := range append(tt.want, "-color_range tv", "-color_primaries bt709", "-color_trc bt709") {
				if !strings.Contains(joined, token) {
					t.Fatalf("args missing %q: %s", token, joined)
				}
			}
			if tt.mode == tonemap.ModeSoftware && !strings.Contains(joined, "-colorspace bt709") {
				t.Fatalf("software args omit explicit output matrix: %s", joined)
			}
			if tt.mode == tonemap.ModeHardware && tt.hwAccel != transcodeHWVideoToolbox && strings.Contains(joined, "-colorspace bt709") {
				t.Fatalf("hardware args request an incompatible software colorspace conversion: %s", joined)
			}
			if tt.hwAccel == transcodeHWVideoToolbox && !strings.Contains(joined, "-colorspace bt709") {
				t.Fatalf("VideoToolbox args omit the required output matrix: %s", joined)
			}
			if tt.mode == tonemap.ModeHardware && strings.Contains(joined, "-pix_fmt yuv420p") {
				t.Fatalf("hardware graph requested a software pixel format conversion: %s", joined)
			}
		})
	}
}

// TestVAAPIToneMapsHDROnVulkan covers the libplacebo recipe the probe freezes
// on AMD GPUs. The graph's filter device is Vulkan, so a plain hwupload would
// hand the VAAPI encoder Vulkan frames, and AMD's VAAPI driver has no
// overlay_vaapi. SDR bases never reach Vulkan and keep the VAAPI-only graph.
func TestVAAPIToneMapsHDROnVulkan(t *testing.T) {
	argsFor := func(kind tonemap.SourceKind, softwareDecode bool, subtitleCodec string) string {
		opts := TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: t.TempDir(), TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			TargetResolution: "1080p", HWAccel: transcodeHWVAAPI, SoftwareVideoDecode: softwareDecode, SourceVideoBitDepth: 10,
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: kind,
			ToneMapFilter: tonemap.HardwareFilterLibplacebo, ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
		}
		if subtitleCodec != "" {
			opts.SubtitleBurnIn, opts.SubtitleTrackIndex, opts.SubtitleCodec = true, 0, subtitleCodec
		}
		return strings.Join(buildFFmpegArgs(opts), " ")
	}
	const vulkanDevices = "vaapi=hw@dr -init_hw_device vulkan=vk@dr -filter_hw_device vk"
	metadata := tonemap.HDRMetadataRemovalFilter()

	for _, kind := range []tonemap.SourceKind{tonemap.SourcePQ, tonemap.SourceHLG, tonemap.SourceDolbyVision} {
		plain := argsFor(kind, false, "")
		if !strings.Contains(plain, vulkanDevices) || !strings.Contains(plain, "-vf "+tonemap.VulkanFilter(kind, 1080)+","+metadata+" ") {
			t.Fatalf("%s graph does not tone map on Vulkan at the target size: %s", kind, plain)
		}
		if decoded := argsFor(kind, true, ""); !strings.Contains(decoded, "-vf format=p010le,"+tonemap.VAAPIDerivedUploadFilter+","+tonemap.VulkanFilter(kind, 1080)) {
			t.Fatalf("%s software-decode graph does not upload to VAAPI: %s", kind, decoded)
		}
		download := tonemap.VulkanDownloadFilter(kind, tonemap.VulkanSize{Height: 1080})
		if strings.Contains(download, "hwdownload") || !strings.HasSuffix(download, ",format=nv12") {
			t.Fatalf("%s subtitle graph should request NV12 directly from libplacebo: %s", kind, download)
		}
		if text := argsFor(kind, false, "subrip"); !strings.Contains(text, "-vf "+download+",subtitles=") || !strings.Contains(text, ",format=nv12,"+tonemap.VAAPIDerivedUploadFilter+","+metadata+" ") {
			t.Fatalf("%s text burn-in graph does not render on the CPU and upload to VAAPI: %s", kind, text)
		}
		bitmap := argsFor(kind, false, "dvd_subtitle")
		wantBitmap := "[0:v:0]" + tonemap.VulkanDownloadFilter(kind, tonemap.VulkanSize{}) + "[vmain];[vmain][0:s:0]overlay=eof_action=pass,scale=-2:1080,format=nv12," +
			tonemap.VAAPIDerivedUploadFilter + "," + metadata + "[vout]"
		if !strings.Contains(bitmap, "-filter_complex "+wantBitmap+" ") {
			t.Fatalf("%s bitmap burn-in graph:\n got %s\nwant %s", kind, bitmap, wantBitmap)
		}
	}

	if dolbyVision := argsFor(tonemap.SourceDolbyVision, false, ""); !strings.Contains(dolbyVision, ",scale_vaapi=format=p010,") ||
		!strings.Contains(dolbyVision, "libplacebo=w=round(iw*1080/ih/2)*2:h=1080:") {
		t.Fatalf("Dolby Vision graph scales before the RPU is applied: %s", dolbyVision)
	}

	sdr := argsFor(tonemap.SourceSDRBT2020, false, "")
	if strings.Contains(sdr, "vulkan") || strings.Contains(sdr, tonemap.HardwareFilterLibplacebo) || !strings.Contains(sdr, "-filter_hw_device hw") {
		t.Fatalf("SDR base layer graph reaches Vulkan: %s", sdr)
	}
}

func TestVulkanPreservesVisibleUHDFrame(t *testing.T) {
	opts := vulkanQueueStartupOpts(t)
	opts.SourceVideoHeight, opts.TargetResolution = 1600, "1600p"
	opts.SubtitleBurnIn, opts.SubtitleCodec, opts.SubtitleTrackIndex = true, "ass", 0
	const frame = "scale_vaapi=w=3840:h=1600:format=p010,hwmap=derive_device=drm"
	for _, graph := range []string{toneMapScaleFilter(opts), toneMappedTextSubtitleFilter(opts)} {
		if !strings.Contains(graph, frame) {
			t.Fatalf("native width depends on decoder padding: %s", graph)
		}
	}
	for _, tc := range []struct{ label, size string }{
		{"800p", "w=1920:h=800:"},
		{"1080p", "w=2592:h=1080:"},
	} {
		opts.TargetResolution = tc.label
		for _, graph := range []string{toneMapScaleFilter(opts), toneMappedTextSubtitleFilter(opts)} {
			if !strings.Contains(graph, "scale_vaapi="+tc.size+"format=p010,") {
				t.Fatalf("wrong visible film size for %s: %s", tc.label, graph)
			}
		}
	}
	opts.TargetResolution = "1600p"
	opts.ToneMapSourceKind = tonemap.SourceDolbyVision
	opts.ToneMapDVConfigPresent, opts.ToneMapDVBLCompatIDPresent = true, true
	opts.ToneMapDVBLPresent, opts.ToneMapDVRPUPresent = true, true
	if graph := toneMapScaleFilter(opts); !strings.Contains(graph, frame) || !strings.Contains(graph, ":apply_dolbyvision=1,") {
		t.Fatalf("Dolby Vision did not receive the visible source frame: %s", graph)
	}
	opts.TargetResolution = "800p"
	for _, graph := range []string{toneMapScaleFilter(opts), toneMappedTextSubtitleFilter(opts)} {
		if !strings.Contains(graph, frame) || !strings.Contains(graph, "libplacebo=w=round(iw*800/ih/2)*2:h=800:") {
			t.Fatalf("expected the visible source size until RPU processing: %s", graph)
		}
	}
	opts.ToneMapPreflightRequired = true
	if graph := toneMapScaleFilter(opts); !strings.Contains(graph, "scale_vaapi=format=p010,") {
		t.Fatalf("changed the preflight route: %s", graph)
	}
}

// TestQSVToneMapBitmapSubtitlesCompositeOnOpenCL keeps bitmap burn-in for HDR
// sources on the OpenCL device after tone mapping: overlay_vaapi or a
// scale_vaapi reading the tone-mapped surface corrupts frames. Fitted PGS
// tracks resize before tonemap_opencl and pad the fitted canvas before upload;
// VobSub stays unfitted and scales on OpenCL afterward. SDR bases never reach
// OpenCL and keep overlay_vaapi.
func TestQSVToneMapBitmapSubtitlesCompositeOnOpenCL(t *testing.T) {
	graphFor := func(kind tonemap.SourceKind, resolution, codec string, softwareDecode bool) string {
		args := buildFFmpegArgs(TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: t.TempDir(), TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			TargetResolution: resolution, HWAccel: transcodeHWQSV, SoftwareVideoDecode: softwareDecode, SourceVideoBitDepth: 10,
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: kind,
			ToneMapFilter: tonemap.HardwareFilterOpenCL, ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleBurnIn: true, SubtitleTrackIndex: 0, SubtitleCodec: codec,
		})
		return args[slices.Index(args, "-filter_complex")+1]
	}

	wantPGS := "[0:v:0]" + tonemap.IntelOpenCLToneMapFilter(tonemap.HardwareFilterOpenCL, tonemap.SourcePQ, 1080) + ",split=3[bsmain][bsref1][bsref2];" +
		gpuPGSFitSubgraph(0, openCLBitmapSubtitleUploadFilter) +
		"[bsmain][sub]overlay_opencl=eof_action=pass," +
		tonemap.IntelOpenCLReturnFilter() + "," + tonemap.QSVInteropFilter() + "," + tonemap.HDRMetadataRemovalFilter() + "[vout]"
	if got := graphFor(tonemap.SourcePQ, "1080p", "hdmv_pgs_subtitle", false); got != wantPGS {
		t.Fatalf("QSV HDR PGS bitmap burn-in graph:\n got %s\nwant %s", got, wantPGS)
	}

	wantVobSub := "[0:v:0]" + tonemap.IntelOpenCLToneMapFilter(tonemap.HardwareFilterOpenCL, tonemap.SourcePQ, 0) + "[vmain];" +
		"[0:s:0]scale=out_color_matrix=bt709:out_range=tv,format=yuva420p,hwupload=derive_device=opencl[sub];" +
		"[vmain][sub]overlay_opencl=eof_action=pass,scale_opencl=w=-2:h=1080," +
		tonemap.IntelOpenCLReturnFilter() + "," + tonemap.QSVInteropFilter() + "," + tonemap.HDRMetadataRemovalFilter() + "[vout]"
	if got := graphFor(tonemap.SourcePQ, "1080p", "dvd_subtitle", false); got != wantVobSub {
		t.Fatalf("QSV HDR VobSub bitmap burn-in graph:\n got %s\nwant %s", got, wantVobSub)
	}

	for _, kind := range []tonemap.SourceKind{tonemap.SourcePQ, tonemap.SourceHLG, tonemap.SourceDolbyVision} {
		for _, resolution := range []string{"1080p", ""} {
			for _, softwareDecode := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %q software decode %t", kind, resolution, softwareDecode), func(t *testing.T) {
					pgsGraph := graphFor(kind, resolution, "hdmv_pgs_subtitle", softwareDecode)
					if strings.HasPrefix(pgsGraph, "[0:v:0]format=p010le,hwupload,") != softwareDecode {
						t.Fatalf("software-decode upload prefix is wrong: %s", pgsGraph)
					}
					toneMap := strings.Index(pgsGraph, tonemap.HardwareFilterOpenCL)
					if toneMap < 0 || strings.Contains(pgsGraph, "overlay_vaapi") || strings.Contains(pgsGraph[toneMap:], "scale_vaapi=w=") {
						t.Fatalf("a VAAPI filter processes the tone-mapped surface: %s", pgsGraph)
					}
					if resolution != "" && !strings.Contains(pgsGraph[:toneMap], "scale_vaapi=w=-2:h=1080:format=p010") {
						t.Fatalf("fitted PGS HDR graph does not scale before tonemap_opencl: %s", pgsGraph)
					}
					if strings.Contains(pgsGraph, "scale_opencl") {
						t.Fatalf("fitted PGS HDR graph unexpectedly scales after overlay_opencl: %s", pgsGraph)
					}
					steps := []string{"overlay_opencl=eof_action=pass,", tonemap.IntelOpenCLReturnFilter() + "," + tonemap.QSVInteropFilter() + ","}
					last := toneMap
					for _, step := range steps {
						index := strings.Index(pgsGraph, step)
						if index <= last {
							t.Fatalf("%q is missing or out of order: %s", step, pgsGraph)
						}
						last = index
					}

					vobGraph := graphFor(kind, resolution, "dvd_subtitle", softwareDecode)
					if resolution == "" && strings.Contains(vobGraph, "scale_opencl") {
						t.Fatalf("unscaled VobSub graph resizes on OpenCL: %s", vobGraph)
					}
					if resolution != "" && !strings.Contains(vobGraph, "overlay_opencl=eof_action=pass,scale_opencl=w=-2:h=1080,") {
						t.Fatalf("scaled VobSub graph does not resize on OpenCL after overlay: %s", vobGraph)
					}
				})
			}
		}
	}

	if graph := graphFor(tonemap.SourceSDRBT2020, "1080p", "hdmv_pgs_subtitle", false); !strings.Contains(graph, "overlay_vaapi=eof_action=pass") || !strings.Contains(graph, "split=3[bsmain][bsref1][bsref2]") {
		t.Fatalf("SDR base layer PGS burn-in does not use fitted overlay_vaapi: %s", graph)
	}
}

// TestSDRBaseGraphsBypassLuminanceToneMapping verifies SDR-compatible bases avoid needless luminance mapping.
func TestSDRBaseGraphsBypassLuminanceToneMapping(t *testing.T) {
	tests := []struct {
		name       string
		mode       tonemap.Mode
		hwAccel    string
		filter     string
		sourceKind tonemap.SourceKind
		want       []string
	}{
		{name: "software BT709", mode: tonemap.ModeSoftware, hwAccel: "none", filter: tonemap.SoftwareFilterHable, sourceKind: tonemap.SourceSDRBT709, want: []string{"color_primaries=bt709", "zscale=p=bt709"}},
		{name: "software BT2020", mode: tonemap.ModeSoftware, hwAccel: "none", filter: tonemap.SoftwareFilterBT2390, sourceKind: tonemap.SourceSDRBT2020, want: []string{"color_primaries=bt2020", "zscale=p=bt709"}},
		{name: "QSV", mode: tonemap.ModeHardware, hwAccel: "qsv", filter: tonemap.HardwareFilterOpenCL, sourceKind: tonemap.SourceSDRBT709, want: []string{"scale_vaapi=format=nv12", "hwmap=derive_device=qsv"}},
		{name: "VAAPI", mode: tonemap.ModeHardware, hwAccel: "vaapi", filter: tonemap.HardwareFilterVAAPI, sourceKind: tonemap.SourceSDRBT2020, want: []string{"scale_vaapi=format=nv12", "h264_vaapi"}},
		{name: "NVENC", mode: tonemap.ModeHardware, hwAccel: "nvenc", filter: tonemap.HardwareFilterCUDA, sourceKind: tonemap.SourceSDRBT2020, want: []string{"hwdownload,format=p010le", "zscale=p=bt709", "-filter_hw_device cu", "-hwaccel_device cu", "format=nv12,hwupload ", "h264_nvenc"}},
		{name: "VideoToolbox", mode: tonemap.ModeHardware, hwAccel: "videotoolbox", filter: tonemap.HardwareFilterVideoToolbox, sourceKind: tonemap.SourceSDRBT2020, want: []string{"scale_vt", "hwdownload,format=p010le,format=nv12", "h264_videotoolbox"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := buildFFmpegArgs(TranscodeOpts{
				InputPath: "/media/dovi.mkv", OutputDir: t.TempDir(), SourceVideoBitDepth: 10,
				FFmpegPath:       videoToolboxTestFFmpegFor(t, tt.hwAccel),
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p", HWAccel: tt.hwAccel,
				ToneMapPolicy: tonemap.PolicyHardwareThenSoftware, ToneMapMode: tt.mode,
				ToneMapSourceKind: tt.sourceKind, ToneMapFilter: tt.filter, ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			})
			joined := strings.Join(args, " ")
			for _, token := range tt.want {
				if !strings.Contains(joined, token) {
					t.Fatalf("args missing %q: %s", token, joined)
				}
			}
			for _, token := range []string{"tonemapx=", "tonemap=hable", "tonemap_vaapi", "tonemap_cuda"} {
				if strings.Contains(joined, token) {
					t.Fatalf("SDR fallback unexpectedly applies luminance tone mapping %q: %s", token, joined)
				}
			}
			if tt.hwAccel == transcodeHWNVENC && !strings.Contains(joined, "sidedata=mode=delete:type=DOVI_RPU_BUFFER") {
				t.Fatalf("NVENC SDR fallback did not remove Dolby Vision side data: %s", joined)
			}
		})
	}
}

// TestNVENCSDRBaseGraphsDownloadBeforeSubtitleComposition verifies CUDA frames return to software before overlays.
func TestNVENCSDRBaseGraphsDownloadBeforeSubtitleComposition(t *testing.T) {
	base := TranscodeOpts{
		InputPath: "/media/dovi.mkv", OutputDir: t.TempDir(), SourceVideoBitDepth: 10,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p", HWAccel: "nvenc",
		ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
		ToneMapSourceKind: tonemap.SourceSDRBT2020, ToneMapFilter: tonemap.HardwareFilterCUDA,
		ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3, SubtitleBurnIn: true, SubtitleTrackIndex: 0,
	}
	for _, codec := range []string{"subrip", "hdmv_pgs_subtitle"} {
		t.Run(codec, func(t *testing.T) {
			opts := base
			opts.SubtitleCodec = codec
			graph := strings.Join(buildFFmpegArgs(opts), " ")
			download := strings.Index(graph, "hwdownload,format=p010le")
			convert := strings.Index(graph, "zscale=p=bt709")
			compose := strings.Index(graph, "subtitles=")
			if codec == "hdmv_pgs_subtitle" {
				compose = strings.Index(graph, "split[bsmain][bsref]")
			}
			upload := strings.LastIndex(graph, "format=nv12,hwupload")
			if download < 0 || convert <= download || compose <= convert || upload <= compose || strings.Contains(graph, "hwupload_cuda") {
				t.Fatalf("unsafe filter order: %s", graph)
			}
			if !strings.Contains(graph, "sidedata=mode=delete:type=DOVI_RPU_BUFFER") {
				t.Fatalf("NVENC SDR subtitle graph did not remove Dolby Vision side data: %s", graph)
			}
		})
	}
}

func TestResolveEffectiveTranscodeHWAccel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts TranscodeOpts
		want string
	}{
		{
			name: "hardware video transcode",
			opts: TranscodeOpts{HWAccel: "qsv", SourceVideoCodec: "h264", TargetCodecVideo: "h264"},
			want: "qsv",
		},
		{
			name: "copy video does not use hardware encode",
			opts: TranscodeOpts{HWAccel: "qsv", SourceVideoCodec: "h264", TargetCodecVideo: "copy"},
			want: "none",
		},
		{
			name: "mpeg4 part 2 falls back to software",
			opts: TranscodeOpts{HWAccel: "vaapi", SourceVideoCodec: "mpeg4", TargetCodecVideo: "h264"},
			want: "none",
		},
		{
			name: "nvenc passthrough",
			opts: TranscodeOpts{HWAccel: "nvenc", SourceVideoCodec: "h264", TargetCodecVideo: "h264"},
			want: "nvenc",
		},
		{
			name: "qsv keeps hardware encode with software decode",
			opts: TranscodeOpts{HWAccel: "qsv", SourceVideoCodec: "h264", SoftwareVideoDecode: true, TargetCodecVideo: "h264"},
			want: "qsv",
		},
		{
			name: "explicit nvenc with software decode falls back to software encode",
			opts: TranscodeOpts{HWAccel: "nvenc", SourceVideoCodec: "h264", SoftwareVideoDecode: true, TargetCodecVideo: "h264"},
			want: "none",
		},
		{
			name: "automatic mixed stage keeps nvenc with software decode",
			opts: TranscodeOpts{HWAccel: "nvenc", SourceVideoCodec: "h264", SoftwareVideoDecode: true, TargetCodecVideo: "h264", nvencSoftwareDecode: true},
			want: "nvenc",
		},
		{
			name: "mixed permission never splices into a tone-map recipe",
			opts: TranscodeOpts{HWAccel: "nvenc", SourceVideoCodec: "hevc", SoftwareVideoDecode: true, TargetCodecVideo: "h264", nvencSoftwareDecode: true, ToneMapMode: tonemap.ModeHardware},
			want: "none",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveEffectiveTranscodeHWAccel(tt.opts); got != tt.want {
				t.Fatalf("resolveEffectiveTranscodeHWAccel() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReconstructSkipsUnusedHardwareProbes(t *testing.T) {
	env := setupHWAccelTest(t)
	env.addRenderDevice(t, "renderD128", "0x8086")
	for _, tc := range []struct{ source, target string }{{"h264", "copy"}, {"mpeg4", "h264"}} {
		ffmpeg := writeFakeFFmpeg(t, successfulQSVProbe())
		pipeline := NewAutoTranscodePipeline(t.Context(), TranscodeOpts{
			FFmpegPath: ffmpeg.path, HWAccel: HWAccelAuto,
			SourceVideoCodec: tc.source, TargetCodecVideo: tc.target,
		})
		session, err := StartReconstructTranscode(t.Context(), pipeline, TranscodeStartup{
			LegacyRetry: TranscodeStartupRetryAccelChange,
			Start: func(ctx context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
				return fakeStartupSession(t, normalizeTranscodeOptsContext(ctx, opts), t.TempDir(), true, false), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := session.Opts().HWAccel; got != HWAccelNone {
			t.Errorf("%s to %s selected %q, want no hardware", tc.source, tc.target, got)
		}
		if log, err := os.ReadFile(ffmpeg.logPath); err == nil {
			t.Errorf("%s to %s ran hardware probes:\n%s", tc.source, tc.target, log)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestNormalizeTranscodeOptsVideoToolboxHonorsCallerDeadline(t *testing.T) {
	setupHWAccelTest(t)
	ffmpeg := writeFakeFFmpeg(t, fakeFFmpegProbe{hang: true})
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()

	started := time.Now()
	opts := normalizeTranscodeOptsContext(ctx, TranscodeOpts{
		FFmpegPath:        ffmpeg.path,
		HWAccel:           transcodeHWVideoToolbox,
		TargetCodecVideo:  "h264",
		TargetBitrateKbps: 2000,
	})
	if opts.HWAccel != HWAccelNone {
		t.Fatalf("HWAccel = %q, want software after caller deadline", opts.HWAccel)
	}
	if elapsed := time.Since(started); elapsed >= 150*time.Millisecond {
		t.Fatalf("normalization took %s, want less than the probe command timeout", elapsed)
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("context error = %v, want deadline exceeded", ctx.Err())
	}

	// Let the bounded shared probe finish before setupHWAccelTest restores its
	// package globals during cleanup.
	_ = cachedVideoToolboxProbe(ffmpeg.path)
}

func TestAppendAudioArgsNormalizesEveryAACEncodeAndBoostsOnlySurroundToStereo(t *testing.T) {
	const boostFilter = "aresample=out_chlayout=stereo:async=1,alimiter=level_in=2:limit=0.794328235:attack=5:release=50:level=false:latency=true"
	const normalizeFilter = "aresample=async=1"
	tests := []struct {
		name           string
		codec          string
		sourceChannels int
		targetChannels int
		wantFilter     string
	}{
		{name: "AAC alias to stereo", codec: " AAC ", sourceChannels: 8, targetChannels: 2, wantFilter: boostFilter},
		{name: "DTS 5.1 to AAC stereo", codec: "aac", sourceChannels: 6, targetChannels: 2, wantFilter: boostFilter},
		{name: "TrueHD 7.1 to default AAC stereo", sourceChannels: 8, targetChannels: 2, wantFilter: boostFilter},
		{name: "EAC3 surround to default AAC stereo", codec: "aac", sourceChannels: 6, wantFilter: boostFilter},
		{name: "opus has no versioned boost recipe", codec: "opus", sourceChannels: 6},
		{name: "unknown codec AAC fallback", codec: "unknown", sourceChannels: 6, targetChannels: 2, wantFilter: normalizeFilter},
		{name: "stereo AAC encode", codec: "aac", sourceChannels: 2, targetChannels: 2, wantFilter: normalizeFilter},
		{name: "unknown source channels", codec: "aac", targetChannels: 2, wantFilter: normalizeFilter},
		{name: "surround to AAC mono", codec: "aac", sourceChannels: 6, targetChannels: 1, wantFilter: normalizeFilter},
		{name: "negative target resolves to ordinary AAC stereo", codec: "aac", sourceChannels: 6, targetChannels: -1, wantFilter: normalizeFilter},
		{name: "noncanonical target resolves to ordinary AAC stereo", codec: "aac", sourceChannels: 6, targetChannels: 3, wantFilter: normalizeFilter},
		{name: "surround AAC preserved", codec: "aac", sourceChannels: 6, targetChannels: 6, wantFilter: normalizeFilter},
		{name: "copy", codec: "copy", sourceChannels: 6, targetChannels: 2},
		{name: "ac3 preserves source layout", codec: "ac3", sourceChannels: 6, targetChannels: 2},
		{name: "eac3 preserves source layout", codec: "eac3", sourceChannels: 6, targetChannels: 2},
		{name: "stereo opus encode", codec: "opus", sourceChannels: 2, targetChannels: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, want := IsAudioToAACStereoDownmixV3(tt.sourceChannels, tt.codec, tt.targetChannels), tt.wantFilter == boostFilter; got != want {
				t.Fatalf("downmix recipe match = %t, want %t", got, want)
			}
			args := appendAudioArgs(nil, TranscodeOpts{
				TargetCodecAudio:    tt.codec,
				SourceAudioChannels: tt.sourceChannels,
				TargetAudioChannels: tt.targetChannels,
			})
			var gotFilter string
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-af" {
					gotFilter = args[i+1]
					break
				}
			}
			if gotFilter != tt.wantFilter {
				t.Fatalf("audio filter = %q, want %q; args=%s", gotFilter, tt.wantFilter, strings.Join(args, " "))
			}
		})
	}
}

// videoToolboxTestFFmpeg supplies a fake VideoToolbox-capable ffmpeg so the
// argument tests validate construction independent of the host OS: the
// builder's encoder probe must succeed on Linux CI as well as macOS.
func videoToolboxTestFFmpeg(t *testing.T) string {
	t.Helper()
	resetHWProbeCacheForTest()
	t.Cleanup(resetHWProbeCacheForTest)
	return writeFakeFFmpeg(t, successfulVideoToolboxProbe()).path
}

func videoToolboxTestFFmpegFor(t *testing.T, hwAccel string) string {
	t.Helper()
	if hwAccel != transcodeHWVideoToolbox {
		return ""
	}
	return videoToolboxTestFFmpeg(t)
}

// nvencMixedStageOpts returns the automatic pipeline's CPU-decode + NVENC stage.
func nvencMixedStageOpts(t *testing.T, opts TranscodeOpts) TranscodeOpts {
	t.Helper()
	pipeline := newResolvedAutoTranscodePipeline(opts, newAutoTranscodePipelineCache())
	if !pipeline.AdvanceAfterFailure("") {
		t.Fatal("expected mixed stage")
	}
	mixed := pipeline.Current()
	if mixed.HWAccel != transcodeHWNVENC || !mixed.SoftwareVideoDecode {
		t.Fatalf("mixed stage = hw_accel %q, software_decode %v", mixed.HWAccel, mixed.SoftwareVideoDecode)
	}
	return mixed
}

// nvencMixedOpts is an NVENC transcode the automatic pipeline can split into
// CPU decode plus NVENC encode; a subtitle codec turns on burn-in of track 1.
func nvencMixedOpts(hwDevice, subtitleCodec string) TranscodeOpts {
	opts := TranscodeOpts{
		InputPath:         "/media/movie.mkv",
		OutputDir:         "/tmp/out",
		SessionID:         "session-nvenc-mixed",
		SourceVideoCodec:  "hevc",
		TargetCodecVideo:  "h264",
		TargetCodecAudio:  "aac",
		SegmentDuration:   2,
		HWAccel:           transcodeHWNVENC,
		HWDevice:          hwDevice,
		TargetResolution:  "720p",
		TargetBitrateKbps: 2000,
	}
	if subtitleCodec != "" {
		opts.SubtitleTrackIndex, opts.SubtitleBurnIn, opts.SubtitleCodec = 1, true, subtitleCodec
	}
	return opts
}

func nvencAutomaticFullHardwareStage(_ *testing.T, opts TranscodeOpts) TranscodeOpts {
	return newResolvedAutoTranscodePipeline(opts, newAutoTranscodePipelineCache()).Current()
}

var recipeTokenEncoders = []string{"h264_qsv", "h264_vaapi", "h264_nvenc", "libx264", "hevc_qsv", "hevc_nvenc"}

var toneMapSubtitleBase = TranscodeOpts{
	InputPath: "/media/hdr.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
	HWAccel: "none", ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware, ToneMapSourceKind: tonemap.SourcePQ,
	ToneMapFilter: "tonemapx", ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3, SubtitleBurnIn: true, SubtitleTrackIndex: 0,
}

var videoToolboxToneMapSubtitleBase = TranscodeOpts{
	InputPath: "/media/hdr.mkv", SourceVideoBitDepth: 10,
	TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
	HWAccel: transcodeHWVideoToolbox, ToneMapPolicy: tonemap.PolicyHardwareOnly,
	ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ,
	ToneMapFilter:        tonemap.HardwareFilterVideoToolbox,
	ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
	SubtitleBurnIn:       true, SubtitleTrackIndex: 0,
}

// pgsComposite is the CPU PGS composite on [vmain] that fits subtitle track
// index to the frame.
func pgsComposite(index int) string {
	return fmt.Sprintf("[vmain]split[bsmain][bsref];[0:s:%d]premultiply=inplace=1[bspre];"+
		"[bspre][bsref]scale=w='min(rw,iw*rw/(ih*rdar))':h='min(rh,ih*rdar*rh/iw)':eval=frame[bsub];"+
		"[bsmain][bsub]overlay=x=(main_w-overlay_w)/2:y=(main_h-overlay_h)/2:eof_action=pass:alpha=premultiplied", index)
}

// gpuPGSFitSubgraph is the independent expected GPU PGS canvas-fitting and
// transparent-padding subgraph feeding [sub] before a GPU overlay filter.
func gpuPGSFitSubgraph(index int, subUpload string) string {
	seed := fmt.Sprintf(
		"[0:s:%d]split[bfg][bbg];[bbg]scale=w=1:h=1:flags=neighbor:eval=frame,format=rgba,lut=c0=0:c1=0:c2=0:c3=0[bpx];",
		index,
	)
	scaleStage := "[bpx][bsref1]scale=w=rw:h=rh:flags=neighbor:eval=frame,format=rgba[bcanvas];" +
		"[bfg][bsref2]scale=w='min(rw,iw*rw/(ih*rdar))':h='min(rh,ih*rdar*rh/iw)':eval=frame,format=rgba[bsub];"
	return seed + scaleStage +
		"[bcanvas][bsub]overlay=x=(main_w-overlay_w)/2:y=(main_h-overlay_h)/2:format=rgb:eof_action=pass," +
		subUpload + "[sub];"
}

// TestPGSBurnInWithoutScaleReferenceKeepsPlainOverlay verifies that an FFmpeg
// older than 7.1 gets the VobSub graph for PGS, which it can parse.
func TestPGSBurnInWithoutScaleReferenceKeepsPlainOverlay(t *testing.T) {
	previous := scaleReferenceSupported
	t.Cleanup(func() { scaleReferenceSupported = previous })
	var probed []string
	scaleReferenceSupported = func(bin string) bool {
		probed = append(probed, bin)
		return false
	}

	opts := TranscodeOpts{
		InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-pgs-old-ffmpeg", SourceVideoCodec: "h264",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "none", TargetResolution: "1080p",
		SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle", FFmpegPath: "/opt/old/ffmpeg",
	}
	joined := strings.Join(buildFFmpegArgs(opts), " ")
	want := "-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]null[vmain];[vmain][0:s:2]overlay=eof_action=pass,scale=-2:1080[vout]"
	if !strings.Contains(joined, want) {
		t.Fatalf("args missing plain overlay graph %q:\n%s", want, joined)
	}
	if strings.Contains(joined, "split[bsmain]") {
		t.Fatalf("args fit PGS without scale reference support:\n%s", joined)
	}
	if len(probed) == 0 || slices.ContainsFunc(probed, func(bin string) bool { return bin != "/opt/old/ffmpeg" }) {
		t.Fatalf("probed %q, want only the configured /opt/old/ffmpeg", probed)
	}
}

func withSubtitle(opts TranscodeOpts, codec string) TranscodeOpts {
	opts.SubtitleCodec = codec
	return opts
}

var mixedStageWant = []string{"-vf bwdif=mode=send_frame:deint=interlaced,format=nv12,hwupload,scale_cuda=w=-2:h=720:interp_algo=lanczos:format=nv12", "-c:v h264_nvenc"}

// Mixed stages decode on the CPU, upload with the device-aware hwupload
// (hwupload_cuda ignores -filter_hw_device), and let FFmpeg autorotate.
var mixedStageForbid = []string{"-hwaccel cuda", "-hwaccel_device", "hwupload_cuda", "-noautorotate"}

var fullHardwareNVENC = []string{"-c:v h264_nvenc", "-hwaccel cuda -hwaccel_output_format cuda -noautorotate -hwaccel_device 1 -threads 1 ", "-vf bwdif_cuda=mode=send_frame:deint=interlaced,scale_cuda=w=-2:h=720:interp_algo=lanczos:format=nv12"}

func textBurnInDepth(name, hwAccel string, bitDepth int, wantVF string) ffmpegArgsTokenCase {
	return ffmpegArgsTokenCase{
		name: "text burn-in downloads source depth " + name,
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-srt-" + name,
			SourceVideoCodec: "hevc", SourceVideoProfile: "main10", SourceVideoBitDepth: bitDepth,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: hwAccel, TargetResolution: "720p",
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		want:   []string{wantVF},
		forbid: []string{"hwdownload,format=yuv420p"},
	}
}

func mpeg4Part2(hwAccel string) ffmpegArgsTokenCase {
	return ffmpegArgsTokenCase{
		name: "mpeg4 part 2 disables hardware decode " + hwAccel,
		opts: TranscodeOpts{
			InputPath: "/media/xvid.avi", OutputDir: "/tmp/out", SessionID: "session-xvid", SourceVideoCodec: "mpeg4",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: hwAccel,
			TargetResolution: "420p", TargetBitrateKbps: 720,
		},
		want:   []string{"-c:v libx264", "-vf bwdif=mode=send_frame:deint=interlaced,scale=-2:420"},
		forbid: []string{"-hwaccel vaapi", "h264_qsv", "h264_vaapi", "scale_vaapi", "hwmap=derive_device=qsv"},
	}
}

func nonQSVForcedIDR(hwAccel string) ffmpegArgsTokenCase {
	return ffmpegArgsTokenCase{
		name: "non-QSV omits forced_idr " + hwAccel,
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-non-qsv-idr", SourceVideoCodec: "vp9",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: hwAccel,
		},
		forbid: []string{"-forced_idr"},
	}
}

var buildFFmpegArgsEmitsRecipeTokensCases = []ffmpegArgsTokenCase{
	{
		name: "software encode at source size still deinterlaces flagged frames",
		opts: TranscodeOpts{
			InputPath: "/media/dvd.mkv", OutputDir: "/tmp/out", SessionID: "session-deinterlace", SourceVideoCodec: "mpeg2video",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: HWAccelNone,
		},
		want:   []string{"-c:v libx264", "-vf bwdif=mode=send_frame:deint=interlaced"},
		forbid: []string{"scale="},
	},
	{
		name: "QSV drops superfast preset",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-1", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: "qsv", FastStart: true, TargetResolution: "1080p", TargetBitrateKbps: 2000,
		},
		want:   []string{"-preset medium"},
		forbid: []string{"-preset superfast"},
	},
	{
		name: "software H.264 fresh start uses balanced preset without sliced-threads penalty",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-start", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: HWAccelNone, FastStart: true, TargetResolution: "1080p", TargetBitrateKbps: 6000,
		},
		want:   []string{"-c:v libx264 -preset faster -crf 22", "-x264-params open-gop=0:mbtree=1:rc-lookahead=15:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1 -maxrate 6000k"},
		forbid: []string{"sliced-threads=1", "rc-lookahead=0", "-level "},
	},
	{
		name: "software H.264 seek restart keeps balanced x264 tuning",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-seek", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: HWAccelNone, SeekSeconds: 300, StartSegmentNumber: 150, TargetResolution: "1080p", TargetBitrateKbps: 6000,
		},
		want:   []string{"-c:v libx264 -preset faster -crf 22", "-x264-params open-gop=0:mbtree=1:rc-lookahead=15:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1 -maxrate 6000k"},
		forbid: []string{"-preset veryfast"},
	},
	{
		name: "software HEVC seek restart stays on veryfast",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-seek-hevc", TargetCodecVideo: "hevc", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: HWAccelNone, SeekSeconds: 300, StartSegmentNumber: 150,
		},
		want:   []string{"-c:v libx265 -preset veryfast"},
		forbid: []string{"-x264-params"},
	},
	{
		name: "prepared H.264 download keeps its own preset",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-prepared", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: HWAccelNone, preparedFileEncode: true,
		},
		want:   []string{"-c:v libx264 -preset medium"},
		forbid: []string{"-x264-params", "-level 4.1"},
	},
	{
		name: "bounds HLS manifest size",
		opts: TranscodeOpts{
			InputPath: "/media/long.mkv", OutputDir: "/tmp/out", SessionID: "session-long", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, TotalDuration: 1_000_000,
		},
		want: []string{"-hls_list_size 50000"},
	},
	{
		// Copy video from the start preserves source timestamps, lifts the
		// AAC priming delay out of the first tfdt, and starts at zero.
		name: "copy video from start uses Jellyfin timestamps",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-copy", TargetCodecVideo: "copy", TargetCodecAudio: "aac",
			SegmentDuration: 2,
		},
		want:   []string{"-copyts", "-avoid_negative_ts make_non_negative", "-start_at_zero"},
		forbid: []string{"-avoid_negative_ts disabled", "-avoid_negative_ts make_zero"},
	},
	{
		name: "copy video applies validated bitstream filter",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-dv7", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
			VideoBitstreamFilter: DV7ToHDR10BitstreamFilter, SegmentDuration: 2,
		},
		want: []string{"-c:v copy -bsf:v dovi_rpu=strip=1,filter_units=remove_types=63 "},
	},
	{
		// Copy video stays copy, seeks before the input, transcodes audio
		// with -noaccurate_seek, and aligns fMP4 segment numbers.
		name: "copy video seek preserves codec copy",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-copy-seek", SeekSeconds: 240.86, StartSegmentNumber: 120,
			TargetCodecVideo: "copy", TargetCodecAudio: "aac", SegmentDuration: 2,
		},
		want:   []string{"-c:v copy", "-c:a aac", "-noaccurate_seek", "-hls_segment_type fmp4", "-start_number 120"},
		forbid: recipeTokenEncoders,
		order:  []string{"-ss", "-i "},
	},
	{
		// MPEG-TS has no tfdt, so the fMP4 negative-timestamp lift does not apply.
		name: "MPEG-TS copy video keeps source timestamps",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-copy-ts", SourceVideoCodec: "hevc",
			TargetCodecVideo: "copy", TargetCodecAudio: "aac", CopyVideoMPEGTS: true, SegmentDuration: 2,
		},
		want:   []string{"-copyts -avoid_negative_ts disabled -start_at_zero"},
		forbid: []string{"make_non_negative"},
	},
	{
		name: "copy video sample entry Dolby Vision",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", SourceVideoCodec: "hevc", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
			VideoSampleEntry: VideoSampleEntryDVH1, SegmentDuration: 2,
		},
		want: []string{"-c:v copy -bsf:v hevc_mp4toannexb -tag:v dvh1 -strict unofficial"},
	},
	{
		// MPEG-TS has no sample entry, but -strict unofficial is what makes the
		// MPEG-TS muxer write the DOVI video stream descriptor, so a preserved
		// Dolby Vision copy keeps its configuration in TS as well.
		name: "MPEG-TS copy video keeps Dolby Vision configuration",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SourceVideoCodec: "hevc", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
			VideoSampleEntry: VideoSampleEntryDVH1, CopyVideoMPEGTS: true, SegmentDuration: 2,
		},
		want:   []string{"-c:v copy -bsf:v hevc_mp4toannexb", "-strict unofficial", "-hls_segment_type mpegts", "seg_%05d.ts"},
		forbid: []string{"movflags=+frag_discont", ".m4s"},
	},
	{
		name: "copy video sample entry HDR10",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", SourceVideoCodec: "hevc", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
			VideoSampleEntry: VideoSampleEntryHVC1, SegmentDuration: 2,
		},
		want:   []string{"-c:v copy -bsf:v hevc_mp4toannexb -tag:v hvc1"},
		forbid: []string{"-strict unofficial"},
	},
	{
		name: "copy video accepts noncanonical codec case",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", TargetCodecVideo: "COPY", TargetCodecAudio: "copy",
			VideoSampleEntry: VideoSampleEntryHVC1, SegmentDuration: 2,
		},
		want: []string{"-c:v copy -tag:v hvc1"},
	},
	{
		name: "encoded transcode preserves existing timestamp policy",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-encoded", SeekSeconds: 2780.63,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		},
		want: []string{"-copyts", "-avoid_negative_ts disabled"},
	},
	mpeg4Part2("qsv"),
	mpeg4Part2("vaapi"),
	{
		// FFmpeg has no VAAPI decoder for WMV2: -hwaccel vaapi decoded it on
		// the CPU and scale_vaapi could not take the frames (#4319).
		name: "WMV2 VAAPI decodes on the CPU and uploads",
		opts: TranscodeOpts{
			InputPath: "/media/movie.wmv", OutputDir: "/tmp/out", SessionID: "session-wmv2", SourceVideoCodec: "wmv2",
			TargetCodecVideo: "hevc", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "vaapi",
			TargetResolution: "1080p", TargetBitrateKbps: 6360,
		},
		want:   []string{"-c:v hevc_vaapi", "format=nv12,hwupload"},
		forbid: []string{"-hwaccel vaapi", "-hwaccel_output_format vaapi"},
	},
	{
		name: "QSV promotes forced segment keyframes to IDR",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-qsv-idr", SourceVideoCodec: "vp9",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "qsv",
		},
		want: []string{"-force_key_frames expr:gte(t,n_forced*2)", "-g 60 -keyint_min 60", "-forced_idr 1"},
	},
	nonQSVForcedIDR("vaapi"),
	nonQSVForcedIDR("nvenc"),
	nonQSVForcedIDR("none"),
	{
		name: "VAAPI scaling uses hardware filter",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vaapi", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "vaapi", TargetResolution: "720p", TargetBitrateKbps: 2000,
		},
		want:   []string{"-hwaccel vaapi", "-vf deinterlace_vaapi=rate=frame:auto=1,scale_vaapi=w=-2:h=720:format=nv12"},
		forbid: []string{"-vf scale=-2:720", "bwdif"},
	},
	{
		// High 10 AVC must software-decode and scale software frames before the upload.
		name: "H.264 High 10 QSV uses software decode upload",
		opts: TranscodeOpts{
			InputPath: "/media/high10.mkv", OutputDir: "/tmp/out", SessionID: "session-high10-pgs-sidecar", SourceVideoCodec: "h264",
			SoftwareVideoDecode: true, TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "qsv",
			TargetResolution: "720p", SubtitleTrackIndex: 2, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want: []string{
			"-init_hw_device vaapi=va:", "-init_hw_device qsv=qs@va", "-c:v h264_qsv",
			"-vf bwdif=mode=send_frame:deint=interlaced,scale=-2:720,format=nv12,hwupload,hwmap=derive_device=qsv,format=qsv",
		},
		forbid: []string{"-hwaccel vaapi", "-hwaccel_output_format vaapi", "hwdownload", "scale_vaapi"},
	},
	{
		name: "H.264 High 10 QSV ASS burn-in uses software frames",
		opts: TranscodeOpts{
			InputPath: "/media/high10.mkv", OutputDir: "/tmp/out", SessionID: "session-high10-ass", SourceVideoCodec: "h264",
			SoftwareVideoDecode: true, TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "qsv",
			TargetResolution: "720p", SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "ass",
		},
		want:   []string{"-vf bwdif=mode=send_frame:deint=interlaced,format=yuv420p,scale=-2:720,subtitles=filename='/media/high10.mkv':si=0,format=nv12,hwupload,hwmap=derive_device=qsv,format=qsv"},
		forbid: []string{"hwdownload", "-hwaccel vaapi"},
	},
	{
		name: "H.264 High 10 QSV bitmap burn-in uses software frames",
		opts: TranscodeOpts{
			InputPath: "/media/high10.mkv", OutputDir: "/tmp/out", SessionID: "session-high10-pgs-burn", SourceVideoCodec: "h264",
			SoftwareVideoDecode: true, TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "qsv",
			TargetResolution: "720p", SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want:   []string{"-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]format=yuv420p,scale=-2:720[vmain];" + pgsComposite(2) + ",format=nv12,hwupload,hwmap=derive_device=qsv,format=qsv[vout]"},
		forbid: []string{"overlay_vaapi", "hwdownload", "-hwaccel vaapi"},
	},
	{
		// PGS scales to the target first, then fits its canvas to the frame.
		// The graph output replaces the raw video mapping, and -vf alongside
		// -filter_complex on one stream is an FFmpeg error.
		name: "bitmap burn-in CPU uses overlay filter_complex",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-pgs", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "none", TargetResolution: "1080p",
			SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want:   []string{"-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]scale=-2:1080[vmain];" + pgsComposite(2) + "[vout]", "-map [vout]", "-c:v libx264"},
		forbid: []string{"-map 0:v:0", "-vf ", "subtitles="},
	},
	{
		// With no target scale the composite reads the deinterlaced frames
		// through a null filter.
		name: "bitmap burn-in CPU fits PGS at the source size",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-pgs-source", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "none",
			SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want: []string{"-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]null[vmain];" + pgsComposite(2) + "[vout]"},
	},
	{
		// VobSub keeps the plain overlay at the source size, then scales.
		name: "bitmap burn-in CPU overlays VobSub at 0,0",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vobsub", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "none", TargetResolution: "1080p",
			SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		want:   []string{"-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]null[vmain];[vmain][0:s:2]overlay=eof_action=pass,scale=-2:1080[vout]"},
		forbid: []string{"split[bsmain]"},
	},
	{
		name: "bitmap burn-in CPU overlays DVB at 0,0",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-dvbsub", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "none", TargetResolution: "720p",
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvb_subtitle",
		},
		want:   []string{"-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]null[vmain];[vmain][0:s:1]overlay=eof_action=pass,scale=-2:720[vout]"},
		forbid: []string{"split[bsmain]"},
	},
	{
		// PGS scales on VAAPI first, fits and centers its canvas on CPU using
		// zero-copy split references, uploads BGRA, and composites via overlay_vaapi.
		name: "bitmap burn-in VAAPI fits PGS on GPU",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-pgs-vaapi", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "vaapi", TargetResolution: "720p",
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want: []string{
			"-filter_complex [0:v:0]deinterlace_vaapi=rate=frame:auto=1[vdeint];[vdeint]scale_vaapi=w=-2:h=720:format=nv12,split=3[bsmain][bsref1][bsref2];" +
				gpuPGSFitSubgraph(1, vaapiBitmapSubtitleUploadFilter) +
				"[bsmain][sub]overlay_vaapi=eof_action=pass,scale_vaapi=format=nv12[vout]",
			"-map [vout]", "-c:v h264_vaapi",
		},
		forbid: []string{"hwdownload", "-vf "},
	},
	{
		// VobSub stays unfitted at source resolution and scales on VAAPI after overlay.
		name: "bitmap burn-in VAAPI overlays VobSub at 0,0",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vobsub-vaapi", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "vaapi", TargetResolution: "720p",
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		want:   []string{"-filter_complex [0:s:1]format=bgra,hwupload[sub];[0:v:0]deinterlace_vaapi=rate=frame:auto=1[vdeint];[vdeint][sub]overlay_vaapi=eof_action=pass,scale_vaapi=w=-2:h=720:format=nv12[vout]", "-map [vout]", "-c:v h264_vaapi"},
		forbid: []string{"hwdownload", "-vf ", "split=3"},
	},
	{
		// GPU composite via overlay_vaapi with fitted PGS, then map the VAAPI
		// surface to QSV for the encoder; the video never leaves hardware memory.
		name: "bitmap burn-in QSV fits PGS on GPU",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-pgs-qsv", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "qsv", TargetResolution: "720p",
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want: []string{
			"-filter_complex [0:v:0]deinterlace_vaapi=rate=frame:auto=1[vdeint];[vdeint]scale_vaapi=w=-2:h=720:format=nv12,split=3[bsmain][bsref1][bsref2];" +
				gpuPGSFitSubgraph(1, vaapiBitmapSubtitleUploadFilter) +
				"[bsmain][sub]overlay_vaapi=eof_action=pass,scale_vaapi=format=nv12,hwmap=derive_device=qsv,format=qsv[vout]",
			"-c:v h264_qsv",
		},
		forbid: []string{"hwdownload", "-vf "},
	},
	{
		name: "bitmap burn-in QSV overlays VobSub at 0,0",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vobsub-qsv", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "qsv", TargetResolution: "720p",
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		want:   []string{"-filter_complex [0:s:1]format=bgra,hwupload[sub];[0:v:0]deinterlace_vaapi=rate=frame:auto=1[vdeint];[vdeint][sub]overlay_vaapi=eof_action=pass,scale_vaapi=w=-2:h=720:format=nv12,hwmap=derive_device=qsv,format=qsv[vout]", "-c:v h264_qsv"},
		forbid: []string{"hwdownload", "-vf ", "split=3"},
	},
	{
		// NVENC GPU bitmap burn-in keeps 10-bit HEVC frames on CUDA: bwdif_cuda,
		// scale_cuda, then a yuv420p picture of its own for overlay_cuda to draw on,
		// with no hwdownload.
		name: "bitmap burn-in NVENC fits PGS on GPU with overlay_cuda",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-pgs-nvenc-10bit", SourceVideoCodec: "hevc",
			SourceVideoProfile: "main10", SourceVideoBitDepth: 10, TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
			HWAccel: "nvenc", HWDevice: "1", TargetResolution: "720p", SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want: []string{
			"-init_hw_device cuda=cu:1 -filter_hw_device cu -hwaccel cuda -hwaccel_device cu -hwaccel_output_format cuda -noautorotate",
			"-filter_complex [0:v:0]bwdif_cuda=mode=send_frame:deint=interlaced[vdeint];[vdeint]scale_cuda=w=-2:h=720:format=nv12,split=3[bsmain][bsref1][bsref2];" +
				gpuPGSFitSubgraph(0, cudaBitmapSubtitleUploadFilter) +
				"[bsmain]scale_cuda=format=yuv420p:passthrough=0[bsdraw];[bsdraw][sub]overlay_cuda=eof_action=pass,scale_cuda=format=nv12[vout]",
			"-map [vout]", "-c:v h264_nvenc",
		},
		forbid: []string{"hwdownload", "hwupload_cuda", "-vf "},
	},
	{
		// NVENC VobSub composites on GPU at source resolution then scales via scale_cuda.
		name: "bitmap burn-in NVENC overlays VobSub on GPU with overlay_cuda",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vobsub-nvenc", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
			HWAccel: "nvenc", TargetResolution: "720p", SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		want: []string{
			"-init_hw_device cuda=cu -filter_hw_device cu -hwaccel cuda -hwaccel_device cu -hwaccel_output_format cuda -noautorotate",
			"-filter_complex [0:v:0]bwdif_cuda=mode=send_frame:deint=interlaced[vdeint];[vdeint]scale_cuda=format=yuv420p[vmain];" +
				"[0:s:1]format=yuva420p,hwupload[sub];" +
				"[vmain][sub]overlay_cuda=eof_action=pass,scale_cuda=w=-2:h=720:format=nv12[vout]",
			"-map [vout]", "-c:v h264_nvenc",
		},
		forbid: []string{"hwdownload", "hwupload_cuda", "split=3"},
	},
	{
		// NVENC HDR tone-mapping + PGS composites directly on CUDA after tonemap_cuda.
		name: "tone map NVENC fits PGS on GPU with tonemap_cuda and overlay_cuda",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "session-hdr-pgs-nvenc",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "1080p",
			HWAccel: "nvenc", HWDevice: "GPU-test-uuid",
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterCUDA,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want: []string{
			"-init_hw_device cuda=cu:GPU-test-uuid -filter_hw_device cu -hwaccel cuda -hwaccel_device cu -hwaccel_output_format cuda -noautorotate",
			"-filter_complex [0:v:0]" + tonemap.SourceParameters(tonemap.SourcePQ) + "," + tonemap.CUDAFilter(tonemap.SourcePQ) +
				",scale_cuda=w=-2:h=1080:format=nv12,split=3[bsmain][bsref1][bsref2];" +
				gpuPGSFitSubgraph(0, cudaBitmapSubtitleUploadFilter) +
				"[bsmain]scale_cuda=format=yuv420p:passthrough=0[bsdraw];[bsdraw][sub]overlay_cuda=eof_action=pass,scale_cuda=format=nv12," + tonemap.HDRMetadataRemovalFilter() + "[vout]",
			"-c:v h264_nvenc", "-color_range tv", "-color_primaries bt709", "-color_trc bt709",
		},
		forbid: []string{"hwdownload", "hwupload_cuda", "-colorspace bt709"},
	},
	{
		// NVENC HDR tone-mapping + VobSub composites on GPU at source resolution, then scales.
		name: "tone map NVENC overlays VobSub on GPU with tonemap_cuda and overlay_cuda",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "session-hdr-vobsub-nvenc",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "1080p",
			HWAccel:       "nvenc",
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourceDolbyVision, ToneMapFilter: tonemap.HardwareFilterCUDA,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   2, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		want: []string{
			"-filter_complex [0:v:0]" + tonemap.SourceParameters(tonemap.SourceDolbyVision) + "," + tonemap.CUDAFilter(tonemap.SourceDolbyVision) +
				",scale_cuda=format=yuv420p[vmain];" +
				"[0:s:2]format=yuva420p,hwupload[sub];" +
				"[vmain][sub]overlay_cuda=eof_action=pass,scale_cuda=w=-2:h=1080:format=nv12," + tonemap.HDRMetadataRemovalFilter() + "[vout]",
		},
		forbid: []string{"hwdownload", "hwupload_cuda", "split=3"},
	},
	{
		// Software encode after GPU tone-map + overlay_cuda still ends in CUDA NV12
		// so appendToneMapFilterArgs' trailing hwdownload,format=nv12 works cleanly.
		name: "tone map NVENC overlay_cuda with softwareEncode downloads NV12",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "session-hdr-pgs-nvenc-swenc",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "hevc", TargetCodecAudio: "aac", SegmentDuration: 2,
			HWAccel: "nvenc", softwareEncode: true,
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourceHLG, ToneMapFilter: tonemap.HardwareFilterCUDA,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want: []string{
			"[bsmain]scale_cuda=format=yuv420p:passthrough=0[bsdraw];[bsdraw][sub]overlay_cuda=eof_action=pass,scale_cuda=format=nv12," + tonemap.HDRMetadataRemovalFilter() + ",hwdownload,format=nv12[vout]",
			"-c:v libx265",
		},
		forbid: []string{"hwupload_cuda"},
	},
	textBurnInDepth("NVENC8Bit", "nvenc", 8, "hwdownload,format=nv12,format=yuv420p,bwdif=mode=send_frame:deint=interlaced,scale=-2:720,subtitles="),
	textBurnInDepth("NVENC10Bit", "nvenc", 10, "hwdownload,format=p010le,format=yuv420p,bwdif=mode=send_frame:deint=interlaced,scale=-2:720,subtitles="),
	textBurnInDepth("VAAPI10Bit", "vaapi", 10, "deinterlace_vaapi=rate=frame:auto=1,hwdownload,format=p010le,format=yuv420p,scale=-2:720,subtitles="),
	textBurnInDepth("QSV10Bit", "qsv", 10, "deinterlace_vaapi=rate=frame:auto=1,hwdownload,format=p010le,format=yuv420p,scale=-2:720,subtitles="),
	{
		name: "text burn-in still uses subtitles filter",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-srt", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: "none", TargetResolution: "1080p", SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		want:   []string{"-vf bwdif=mode=send_frame:deint=interlaced,scale=-2:1080,subtitles=filename='/media/movie.mkv':si=1", "-map 0:v:0"},
		forbid: []string{"-filter_complex"},
	},
	{
		// The API layer forces an encode before a burn-in transcode; if a
		// copy recipe slips through anyway the builder must stay a valid
		// copy command. "-filter_complex_threads" is a legitimate copy-mode
		// arg; only the filter graph option itself must be absent.
		name: "bitmap burn-in with copy video is inert",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-copy-burnin", TargetCodecVideo: "copy", TargetCodecAudio: "aac",
			SegmentDuration: 2, SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want:   []string{"-c:v copy", "-map 0:v:0"},
		forbid: []string{"-filter_complex ", "overlay"},
	},
	{
		name:   "tone map orders text subtitles after pre-scaled software color conversion",
		opts:   withSubtitle(toneMapSubtitleBase, "subrip"),
		order:  []string{"zscale=w=-2:h=1080:f=bilinear", "tonemapx=tonemap=bt2390:peak=100:p=bt709:t=bt709:m=bt709:r=tv:format=yuv420p", "sidedata=mode=delete", "subtitles="},
		forbid: []string{"scale=-2:1080", "zscale=p=bt709"},
	},
	{
		name:   "tone map orders fitted bitmap subtitles after pre-scaled software color conversion",
		opts:   withSubtitle(toneMapSubtitleBase, "hdmv_pgs_subtitle"),
		want:   []string{"[vmain];" + pgsComposite(0) + "[vout]"},
		order:  []string{"zscale=w=-2:h=1080:f=bilinear", "tonemapx=tonemap=bt2390:peak=100:p=bt709:t=bt709:m=bt709:r=tv:format=yuv420p", "split[bsmain][bsref]"},
		forbid: []string{"scale=-2:1080", "zscale=p=bt709"},
	},
	{
		name: "tone map software Dolby Vision keeps full resolution ahead of RPU before text subtitles",
		opts: func() TranscodeOpts {
			opts := withSubtitle(toneMapSubtitleBase, "subrip")
			opts.ToneMapSourceKind = tonemap.SourceDolbyVision
			return opts
		}(),
		order:  []string{"tonemapx=tonemap=bt2390:peak=100:p=bt709:t=bt709:m=bt709:r=tv:format=yuv420p:apply_dovi=1", "scale=-2:1080", "subtitles="},
		forbid: []string{"zscale=w=-2:h=1080"},
	},
	{
		name: "tone map software unfitted bitmap subtitle scales after overlay",
		opts: withSubtitle(toneMapSubtitleBase, "dvd_subtitle"),
		order: []string{
			"tonemapx=tonemap=bt2390:peak=100:p=bt709:t=bt709:m=bt709:r=tv:format=yuv420p",
			"[vmain][0:s:0]overlay=eof_action=pass,scale=-2:1080[vout]",
		},
		forbid: []string{"zscale=w=-2:h=1080"},
	},
	{
		name: "tone map NVENC text subtitles scale on CUDA before hwdownload",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "session-hdr-srt-nvenc",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "720p",
			HWAccel:       transcodeHWNVENC,
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterCUDA,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		order:  []string{"tonemap_cuda=tonemap=bt2390:peak=100:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0", "scale_cuda=w=-2:h=720:format=nv12", "hwdownload,format=nv12", "subtitles=", "format=nv12,hwupload", "sidedata=mode=delete"},
		forbid: []string{"scale=-2:720"},
	},
	{
		name: "tone map NVENC unscaled text subtitles omit extra scale_cuda before hwdownload",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "session-hdr-srt-nvenc-unscaled",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
			HWAccel:       transcodeHWNVENC,
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterCUDA,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		order:  []string{"tonemap_cuda=tonemap=bt2390:peak=100:format=nv12:p=bt709:t=bt709:m=bt709:r=tv:apply_dovi=0,hwdownload,format=nv12,subtitles=", "format=nv12,hwupload", "sidedata=mode=delete"},
		forbid: []string{"scale_cuda"},
	},
	{
		name: "tone map QSV text subtitles scale before OpenCL and hwdownload",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "session-hdr-srt-qsv",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "720p",
			HWAccel: transcodeHWQSV, HWDevice: "/dev/dri/renderD128",
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterOpenCL,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		order:  []string{"scale_vaapi=w=-2:h=720:format=p010", "tonemap_opencl=", "hwdownload,format=nv12,subtitles=", "format=nv12,hwupload,hwmap=derive_device=qsv:mode=read+write,format=qsv", "sidedata=mode=delete"},
		forbid: []string{"scale=-2:720"},
	},
	{
		name: "tone map QSV Dolby Vision text subtitles scale on OpenCL after RPU reshaping and before hwdownload",
		opts: TranscodeOpts{
			InputPath: "/media/dv.mkv", OutputDir: "/tmp/out", SessionID: "session-dv-srt-qsv",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "720p",
			HWAccel: transcodeHWQSV, HWDevice: "/dev/dri/renderD128",
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourceDolbyVision, ToneMapFilter: tonemap.HardwareFilterOpenCL,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		order:  []string{"scale_vaapi=format=p010", "tonemap_opencl=format=nv12:p=bt709:t=bt709:m=bt709:tonemap=bt2390:peak=100:desat=0:apply_dovi=1", "scale_opencl=w=-2:h=720", "hwmap=derive_device=vaapi:mode=write:reverse=1:extra_hw_frames=16,format=vaapi", "hwdownload,format=nv12,subtitles=", "format=nv12,hwupload,hwmap=derive_device=qsv:mode=read+write,format=qsv", "sidedata=mode=delete"},
		forbid: []string{"scale_vaapi=w=-2:h=720", "scale=-2:720"},
	},
	{
		name: "tone map VAAPI OpenCL Dolby Vision text subtitles scale on OpenCL after RPU reshaping and before hwdownload",
		opts: TranscodeOpts{
			InputPath: "/media/dv.mkv", OutputDir: "/tmp/out", SessionID: "session-dv-srt-vaapi-opencl",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "720p",
			HWAccel: transcodeHWVAAPI, HWDevice: "/dev/dri/renderD128",
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourceDolbyVision, ToneMapFilter: tonemap.HardwareFilterOpenCL,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		order:  []string{"scale_vaapi=format=p010", "tonemap_opencl=format=nv12:p=bt709:t=bt709:m=bt709:tonemap=bt2390:peak=100:desat=0:apply_dovi=1", "scale_opencl=w=-2:h=720", "hwmap=derive_device=vaapi:mode=write:reverse=1:extra_hw_frames=16,format=vaapi", "hwdownload,format=nv12,subtitles=", "format=nv12,hwupload", "sidedata=mode=delete"},
		forbid: []string{"scale_vaapi=w=-2:h=720", "scale=-2:720"},
	},
	{
		name: "tone map VAAPI non-OpenCL text subtitles scale on VAAPI before hwdownload",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "session-hdr-srt-vaapi",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "720p",
			HWAccel: transcodeHWVAAPI, HWDevice: "/dev/dri/renderD128",
			ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
			ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterVAAPI,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
			SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		order:  []string{"tonemap_vaapi=", "scale_vaapi=w=-2:h=720:format=nv12", "hwdownload,format=nv12,subtitles=", "format=nv12,hwupload", "sidedata=mode=delete"},
		forbid: []string{"scale=-2:720"},
	},
	{
		// Interlaced/unprobed VideoToolbox SDR decode outputs software frames, so
		// CPU bwdif and scale apply directly without a roundtrip, and no x264 preset is used.
		name: "VideoToolbox H.264 uses software filters",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vt", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "videotoolbox", TargetResolution: "720p", TargetBitrateKbps: 2000,
		},
		videoToolbox: true,
		want: []string{
			"-hwaccel videotoolbox", "-c:v h264_videotoolbox", "-pix_fmt yuv420p", "-vf bwdif=mode=send_frame:deint=interlaced,scale=-2:720:flags=lanczos",
			"-b:v 2000k -maxrate 2000k -bufsize 4000k -bf 2", "-g 72 -keyint_min 72",
		},
		forbid: []string{"-hwaccel_output_format", "-preset", "-spatial_aq"},
	},
	{
		name: "VideoToolbox Hi10P decodes in software",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vt-hi10p", SourceVideoCodec: "h264", SourceVideoProfile: "High 10",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "videotoolbox", TargetBitrateKbps: 2000,
		},
		videoToolbox: true,
		want:         []string{"-c:v h264_videotoolbox"},
		forbid:       []string{"-hwaccel videotoolbox"},
	},
	{
		// Uncapped VideoToolbox HEVC forces Main 8-bit at the portable default bitrate.
		name: "VideoToolbox HEVC forces Main 8-bit",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vt-hevc", SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10",
			SourceVideoBitDepth: 10, TargetCodecVideo: "hevc", TargetCodecAudio: "copy", SegmentDuration: 2, HWAccel: "videotoolbox", TargetResolution: "1080p",
		},
		videoToolbox: true,
		want:         []string{"-c:v hevc_videotoolbox", "-pix_fmt yuv420p -profile:v main", "-b:v 6000k -qmin -1 -qmax -1 -bf 2"},
		forbid:       []string{"-maxrate", "-spatial_aq"},
	},
	{
		name: "VideoToolbox HEVC hardware tone map keeps NV12",
		opts: TranscodeOpts{
			InputPath: "/media/hdr.mkv", SessionID: "session-vt-hevc-tonemap",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "hevc", TargetCodecAudio: "aac", SegmentDuration: 2, TargetResolution: "1080p",
			HWAccel: transcodeHWVideoToolbox, ToneMapPolicy: tonemap.PolicyHardwareThenSoftware,
			ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterVideoToolbox,
			ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
		},
		videoToolbox: true,
		want:         []string{"-c:v hevc_videotoolbox", "hwdownload,format=p010le,format=nv12"},
		forbid:       []string{"-pix_fmt", "-profile:v"},
	},
	{
		name: "VideoToolbox text burn-in stays on CPU filters",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-vt-sub", SourceVideoCodec: "h264",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: "videotoolbox", TargetResolution: "720p",
			SubtitleBurnIn: true, SubtitleTrackIndex: 0, SubtitleCodec: "subrip",
		},
		videoToolbox: true,
		want:         []string{"subtitles="},
		forbid:       []string{"hwdownload", "hwupload"},
	},
	{
		name:         "VideoToolbox tone map downloads before text subtitles",
		opts:         withSubtitle(videoToolboxToneMapSubtitleBase, "subrip"),
		videoToolbox: true,
		order:        []string{"scale_vt=w=-2:h=1080", "hwdownload,format=p010le,format=nv12", "subtitles=", "sidedata=mode=delete"},
		forbid:       []string{"scale=-2:1080"},
	},
	{
		name:         "VideoToolbox tone map downloads before bitmap subtitles",
		opts:         withSubtitle(videoToolboxToneMapSubtitleBase, "hdmv_pgs_subtitle"),
		videoToolbox: true,
		order:        []string{"scale_vt=w=-2:h=1080", "hwdownload,format=p010le,format=nv12[vmain];" + pgsComposite(0), "sidedata=mode=delete"},
		forbid:       []string{"scale=-2:1080"},
	},
	{
		name:   "NVENC mixed stage uploads to default device",
		opts:   nvencMixedOpts("", ""),
		stage:  nvencMixedStageOpts,
		want:   append([]string{"-init_hw_device cuda=cu -filter_hw_device cu"}, mixedStageWant...),
		forbid: mixedStageForbid,
	},
	{
		name:   "NVENC mixed stage uploads to configured device",
		opts:   nvencMixedOpts("1", ""),
		stage:  nvencMixedStageOpts,
		want:   append([]string{"-init_hw_device cuda=cu:1 -filter_hw_device cu"}, mixedStageWant...),
		forbid: mixedStageForbid,
	},
	{
		name:   "NVENC mixed stage text burn-in uploads without download",
		opts:   nvencMixedOpts("1", "subrip"),
		stage:  nvencMixedStageOpts,
		want:   []string{"-vf bwdif=mode=send_frame:deint=interlaced,format=yuv420p,scale=-2:720,subtitles=filename='/media/movie.mkv':si=1,format=nv12,hwupload ", "-init_hw_device cuda=cu:1 -filter_hw_device cu", "-c:v h264_nvenc"},
		forbid: []string{"hwdownload", "hwupload_cuda"},
	},
	{
		name:   "NVENC mixed stage bitmap burn-in uploads without download",
		opts:   nvencMixedOpts("1", "hdmv_pgs_subtitle"),
		stage:  nvencMixedStageOpts,
		want:   []string{"-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]format=yuv420p,scale=-2:720[vmain];" + pgsComposite(1) + ",format=nv12,hwupload[vout]", "-init_hw_device cuda=cu:1 -filter_hw_device cu", "-c:v h264_nvenc"},
		forbid: []string{"hwdownload", "hwupload_cuda"},
	},
	{
		name: "NVENC full hardware default device",
		opts: nvencMixedOpts("", ""),
		want: []string{"-hwaccel cuda -hwaccel_output_format cuda -noautorotate"},
	},
	{
		name:   "NVENC full hardware explicit",
		opts:   nvencMixedOpts("1", ""),
		want:   fullHardwareNVENC,
		forbid: []string{"-init_hw_device", "-filter_hw_device"},
	},
	{
		name:   "NVENC full hardware automatic stage",
		opts:   nvencMixedOpts("1", ""),
		stage:  nvencAutomaticFullHardwareStage,
		want:   fullHardwareNVENC,
		forbid: []string{"-init_hw_device", "-filter_hw_device"},
	},
}

// TestBuildFFmpegArgsEmitsRecipeTokens pins the argv each recipe produces:
// every want token must appear, no forbid token may, and order tokens must
// appear in that order (first occurrence of each).
func TestBuildFFmpegArgsEmitsRecipeTokens(t *testing.T) {
	for _, tc := range buildFFmpegArgsEmitsRecipeTokensCases {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			if opts.OutputDir == "" {
				opts.OutputDir = t.TempDir()
			}
			if tc.videoToolbox {
				opts.FFmpegPath = videoToolboxTestFFmpeg(t)
			}
			if tc.stage != nil {
				opts = tc.stage(t, opts)
			}
			joined := strings.Join(buildFFmpegArgs(opts), " ")
			for _, token := range tc.want {
				if !strings.Contains(joined, token) {
					t.Errorf("args missing %q: %s", token, joined)
				}
			}
			for _, token := range tc.forbid {
				if strings.Contains(joined, token) {
					t.Errorf("args contain forbidden %q: %s", token, joined)
				}
			}
			last := -1
			for _, token := range tc.order {
				index := strings.Index(joined, token)
				if index < 0 || index <= last {
					t.Fatalf("tokens %v are not ordered in %s", tc.order, joined)
				}
				last = index
			}
		})
	}
}

type ffmpegArgsTokenCase struct {
	name         string
	opts         TranscodeOpts
	videoToolbox bool // run against a fake VideoToolbox-capable ffmpeg
	stage        func(*testing.T, TranscodeOpts) TranscodeOpts
	want         []string
	forbid       []string
	order        []string
}

// TestStartTranscodeRejectsUnvalidatedRecipes covers admission of bitstream
// filter, sample-entry, and HLS video range recipes before FFmpeg starts.
func TestStartTranscodeRejectsUnvalidatedRecipes(t *testing.T) {
	for _, tc := range []struct {
		opts    TranscodeOpts
		wantErr string
	}{
		{TranscodeOpts{VideoBitstreamFilter: "arbitrary_filter=1", TargetCodecVideo: "copy"}, "unsupported video bitstream filter recipe"},
		{TranscodeOpts{VideoBitstreamFilter: DV7ToHDR10BitstreamFilter, TargetCodecVideo: "h264"}, "unsupported video bitstream filter recipe"},
		{TranscodeOpts{TargetCodecVideo: "copy", VideoSampleEntry: "dvhe"}, "unsupported video sample-entry recipe"},
		{TranscodeOpts{TargetCodecVideo: "h264", VideoSampleEntry: VideoSampleEntryDVH1}, "unsupported video sample-entry recipe"},
		// The range is written into the playlist verbatim.
		{TranscodeOpts{TargetCodecVideo: "copy", VideoRange: "PQ\n#EXT-X-ENDLIST"}, "unsupported HLS video range"},
		{TranscodeOpts{TargetCodecVideo: "h264", VideoRange: HLSVideoRangePQ}, "unsupported HLS video range"},
	} {
		if _, err := StartTranscode(context.Background(), tc.opts); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("StartTranscode(%+v) error = %v, want %q", tc.opts, err, tc.wantErr)
		}
	}
}

// The alias for an fspath-encoded input must point at the real file name, and
// a restart that finds the alias already in place must accept it.
func TestPrepareSubtitleFilterInputLinksDecodedNonUTF8Path(t *testing.T) {
	outputDir := t.TempDir()
	rawInput := "/media/B\xe5rd.mkv"
	opts := TranscodeOpts{
		InputPath:          fspath.Encode(rawInput),
		OutputDir:          outputDir,
		SubtitleBurnIn:     true,
		SubtitleTrackIndex: 0,
		SubtitleCodec:      "subrip",
	}

	for attempt := range 2 {
		if err := prepareSubtitleFilterInput(t.Context(), &opts); err != nil {
			t.Fatalf("prepareSubtitleFilterInput() attempt %d error = %v", attempt, err)
		}
	}
	target, err := os.Readlink(filepath.Join(outputDir, subtitleFilterAliasName))
	if err != nil {
		t.Fatalf("read subtitle filter alias: %v", err)
	}
	if target != rawInput {
		t.Fatalf("subtitle filter alias target = %q, want %q", target, rawInput)
	}
}

// A probe that can't start FFmpeg isn't a "no": it isn't cached, so a later
// transcode asks again instead of losing the fit until a restart, but not the
// very next one, which would pay the probe's timeout again.
func TestScaleReferenceProbeDoesNotCacheAFailedStart(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "missing-ffmpeg")
	if supportsScaleReference(bin) {
		t.Fatal("a missing binary reported support")
	}
	scaleReferenceMu.Lock()
	_, cached := scaleReferenceCache[bin]
	retry, backingOff := scaleReferenceRetry[bin]
	scaleReferenceMu.Unlock()
	if cached {
		t.Fatal("a probe that could not start was cached")
	}
	if !backingOff || !retry.After(time.Now()) {
		t.Fatal("a probe that could not start is retried on the next transcode; want it to wait")
	}
}

// TestNVENCBitmapBurnInFallsBackToCPUWhenOverlayCUDAUnavailable verifies both
// SDR (preserving 10-bit p010le download depth) and HDR tonemap_cuda graphs
// fall back to the CPU roundtrip when overlay_cuda is unavailable or fails
// verification.
func TestNVENCBitmapBurnInFallsBackToCPUWhenOverlayCUDAUnavailable(t *testing.T) {
	prevOverlay := overlayCUDASupported
	t.Cleanup(func() { overlayCUDASupported = prevOverlay })
	var probedBins, probedDevices []string
	overlayCUDASupported = func(_ context.Context, bin, device string) bool {
		probedBins = append(probedBins, bin)
		probedDevices = append(probedDevices, device)
		return false
	}

	sdrOpts := TranscodeOpts{
		InputPath: "/media/movie.mkv", OutputDir: t.TempDir(), SessionID: "session-pgs-nvenc-fallback-sdr",
		SourceVideoCodec: "hevc", SourceVideoProfile: "main10", SourceVideoBitDepth: 10,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		HWAccel: "nvenc", HWDevice: "1", TargetResolution: "720p", FFmpegPath: "/opt/no-overlay/ffmpeg",
		SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
	}
	sdrJoined := strings.Join(buildFFmpegArgs(sdrOpts), " ")
	wantSDR := "-filter_complex [0:v:0]hwdownload,format=p010le,format=yuv420p,bwdif=mode=send_frame:deint=interlaced,scale=-2:720[vmain];" + pgsComposite(0) + ",format=nv12,hwupload[vout]"
	if !strings.Contains(sdrJoined, wantSDR) {
		t.Fatalf("NVENC SDR fallback missing CPU roundtrip %q:\n%s", wantSDR, sdrJoined)
	}
	for _, forbid := range []string{"overlay_cuda", "hwdownload,format=yuv420p", "hwupload_cuda"} {
		if strings.Contains(sdrJoined, forbid) {
			t.Fatalf("NVENC SDR fallback contains forbidden %q:\n%s", forbid, sdrJoined)
		}
	}

	hdrOpts := TranscodeOpts{
		InputPath: "/media/hdr.mkv", OutputDir: t.TempDir(), SessionID: "session-pgs-nvenc-fallback-hdr",
		SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		HWAccel: "nvenc", HWDevice: "1", TargetResolution: "1080p", FFmpegPath: "/opt/no-overlay/ffmpeg",
		ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
		ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterCUDA,
		ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
		SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
	}
	hdrJoined := strings.Join(buildFFmpegArgs(hdrOpts), " ")
	wantHDR := "-filter_complex [0:v:0]" + tonemap.SourceParameters(tonemap.SourcePQ) + "," +
		tonemap.CUDAFilter(tonemap.SourcePQ) + ",scale_cuda=w=-2:h=1080:format=nv12,hwdownload,format=nv12[vmain];" +
		pgsComposite(0) + ",format=nv12,hwupload," + tonemap.HDRMetadataRemovalFilter() + "[vout]"
	if !strings.Contains(hdrJoined, wantHDR) {
		t.Fatalf("NVENC HDR fallback missing CPU roundtrip %q:\n%s", wantHDR, hdrJoined)
	}
	for _, args := range []string{sdrJoined, hdrJoined, strings.Join(buildPrepareFileArgs(hdrOpts, "/tmp/out.mp4"), " ")} {
		assertTokens(t, args, []string{"-init_hw_device cuda=cu:1", "-filter_hw_device cu", "-hwaccel_device cu"}, []string{"hwupload_cuda", "overlay_cuda"})
	}
	if len(probedBins) == 0 || slices.ContainsFunc(probedBins, func(b string) bool { return b != "/opt/no-overlay/ffmpeg" }) {
		t.Fatalf("probed ffmpeg paths = %q, want only /opt/no-overlay/ffmpeg", probedBins)
	}
	if len(probedDevices) == 0 || slices.ContainsFunc(probedDevices, func(d string) bool { return d != "1" }) {
		t.Fatalf("probed devices = %q, want only 1", probedDevices)
	}
}

// TestGPUPGSBurnInWithoutScaleReferenceKeepsPlainOverlay verifies that the
// GPU composites keep the plain 0,0 overlay, scaled after it, when FFmpeg's
// scale has no reference input to fit the PGS canvas with.
func TestGPUPGSBurnInWithoutScaleReferenceKeepsPlainOverlay(t *testing.T) {
	prevScaleRef := scaleReferenceSupported
	t.Cleanup(func() { scaleReferenceSupported = prevScaleRef })
	scaleReferenceSupported = func(string) bool { return false }

	backends := []struct {
		name           string
		opts           TranscodeOpts
		postScaleToken string
	}{
		{
			name: "NVENC SDR",
			opts: TranscodeOpts{
				InputPath: "/media/movie.mkv", SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
				SegmentDuration: 2, HWAccel: "nvenc", TargetResolution: "720p",
				SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
			},
			postScaleToken: "overlay_cuda=eof_action=pass,scale_cuda=w=-2:h=720:format=nv12",
		},
		{
			name: "VAAPI SDR",
			opts: TranscodeOpts{
				InputPath: "/media/movie.mkv", SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
				SegmentDuration: 2, HWAccel: "vaapi", TargetResolution: "720p",
				SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
			},
			postScaleToken: "overlay_vaapi=eof_action=pass,scale_vaapi=w=-2:h=720:format=nv12",
		},
		{
			name: "QSV HDR OpenCL",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", SourceVideoCodec: "hevc", SourceVideoBitDepth: 10,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
				HWAccel: "qsv", TargetResolution: "1080p",
				ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterOpenCL,
				ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
				SubtitleTrackIndex:   0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
			},
			postScaleToken: "overlay_opencl=eof_action=pass,scale_opencl=w=-2:h=1080,",
		},
	}

	for _, tc := range backends {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.OutputDir = t.TempDir()
			args := buildFFmpegArgs(opts)
			graph := args[slices.Index(args, "-filter_complex")+1]
			if !strings.Contains(graph, tc.postScaleToken) {
				t.Fatalf("missing plain post-scale %q in:\n%s", tc.postScaleToken, graph)
			}
			for _, forbid := range []string{"split=3", "rw"} {
				if strings.Contains(graph, forbid) {
					t.Fatalf("plain fallback unexpectedly contains %q:\n%s", forbid, graph)
				}
			}
		})
	}
}

// TestResolveNVENCOverlayCUDAContextPinsTheStart verifies that a start decides
// overlay_cuda once with its own context: a canceled start returns ctx.Err(),
// and the command builders keep the recorded decision even when the probe
// would now answer differently, so a restart after a seek keeps its compositor.
func TestResolveNVENCOverlayCUDAContextPinsTheStart(t *testing.T) {
	prevOverlay := overlayCUDASupported
	t.Cleanup(func() { overlayCUDASupported = prevOverlay })
	supported := true
	overlayCUDASupported = func(context.Context, string, string) bool { return supported }
	opts := TranscodeOpts{
		InputPath: "/media/movie.mkv", OutputDir: t.TempDir(), SessionID: "session-pin-overlay",
		SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		HWAccel: transcodeHWNVENC, SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := resolveNVENCOverlayCUDAContext(canceled, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled start error = %v, want context.Canceled", err)
	}

	resolved, err := resolveNVENCOverlayCUDAContext(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	supported = false
	if joined := strings.Join(buildFFmpegArgs(resolved), " "); !strings.Contains(joined, "overlay_cuda") {
		t.Fatalf("a start that resolved overlay_cuda lost it when the probe changed:\n%s", joined)
	}
}

// TestResolveBitmapSubtitleFitPinsTheStart verifies that a start records
// whether it fits the PGS canvas, so a scale probe that answers differently
// later cannot move the subtitle at a seek restart.
func TestResolveBitmapSubtitleFitPinsTheStart(t *testing.T) {
	prevScaleRef := scaleReferenceSupported
	t.Cleanup(func() { scaleReferenceSupported = prevScaleRef })
	scaleReferenceSupported = func(string) bool { return false }
	opts := resolveBitmapSubtitleFit(TranscodeOpts{
		InputPath: "/media/movie.mkv", OutputDir: t.TempDir(), SessionID: "session-pin-fit",
		SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		HWAccel: "vaapi", TargetResolution: "720p",
		SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
	})
	scaleReferenceSupported = func(string) bool { return true }
	if graph := strings.Join(buildFFmpegArgs(opts), " "); strings.Contains(graph, "split=3") {
		t.Fatalf("a start that resolved the plain overlay switched to the fitted graph:\n%s", graph)
	}
}

func TestQSVLiveStartupFlagsOmittedForPreparedEncode(t *testing.T) {
	for _, tc := range []struct {
		codec string
		want  []string
	}{
		{codec: transcodeCodecH264, want: []string{"-c:v h264_qsv", "-async_depth 2", "-bf 3", "-mbbrc 1"}},
		{codec: transcodeCodecHEVC, want: []string{"-c:v hevc_qsv", "-low_power 1", "-async_depth 2", "-mbbrc 1", "-extbrc 1", "-gpb 0"}},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			live := strings.Join(buildFFmpegArgs(TranscodeOpts{
				InputPath: "/media/movie.mkv", OutputDir: t.TempDir(),
				SourceVideoCodec: "h264", TargetCodecVideo: tc.codec, TargetCodecAudio: "aac",
				HWAccel: transcodeHWQSV,
			}), " ")
			for _, token := range tc.want {
				if !strings.Contains(live, token) {
					t.Fatalf("live QSV args missing %q:\n%s", token, live)
				}
			}
			for _, forbid := range []string{"-async_depth 1", "-bf 0", "-look_ahead 0"} {
				if strings.Contains(live, forbid) {
					t.Fatalf("live QSV args must not emit legacy %q:\n%s", forbid, live)
				}
			}

			prepared := strings.Join(appendVideoArgs(nil, TranscodeOpts{
				TargetCodecVideo: tc.codec, HWAccel: transcodeHWQSV, preparedFileEncode: true,
			}), " ")
			for _, forbid := range []string{"-async_depth", "-bf 0", "-look_ahead", "-mbbrc"} {
				if strings.Contains(prepared, forbid) {
					t.Fatalf("prepared-file QSV encode unexpectedly included %q:\n%s", forbid, prepared)
				}
			}
		})
	}
}

// Local FFmpeg callers must emit -protocol_whitelist and -format_whitelist
// before local inputs (and inside local ffconcat lists), and the libass
// subtitle burn-in fallback must refuse a DASH manifest disguised as media.
func TestLocalFFmpegCallersEmitFormatWhitelist(t *testing.T) {
	wl := strings.Join(mediacontainer.Demuxers(), ",")
	wantLocalGuard := "-protocol_whitelist file -format_whitelist " + wl + " -i /media/movie.mkv"

	t.Run("buildFFmpegArgs transcode and burn-in", func(t *testing.T) {
		for _, burnIn := range []bool{false, true} {
			args := strings.Join(buildFFmpegArgs(TranscodeOpts{
				InputPath: "/media/movie.mkv", OutputDir: t.TempDir(),
				SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
				SubtitleBurnIn: burnIn, SubtitleTrackIndex: 0, SubtitleCodec: "subrip",
			}), " ")
			if !strings.Contains(args, wantLocalGuard) {
				t.Fatalf("buildFFmpegArgs(burnIn=%t) missing %q:\n%s", burnIn, wantLocalGuard, args)
			}
		}
	})

	t.Run("buildPrepareFileArgs", func(t *testing.T) {
		args := strings.Join(buildPrepareFileArgs(TranscodeOpts{
			InputPath: "/media/movie.mkv", SourceVideoCodec: "h264",
			TargetCodecVideo: "copy", TargetCodecAudio: "aac",
		}, "/tmp/out.mp4"), " ")
		if !strings.Contains(args, wantLocalGuard) {
			t.Fatalf("buildPrepareFileArgs() missing %q:\n%s", wantLocalGuard, args)
		}
	})

	t.Run("buildRemuxArgs and primer concat list", func(t *testing.T) {
		primer := &remuxIDRPrimer{fileURL: "'file:/media/movie.mkv'", firstPTS: 0, anchorPTS: 10, anchorSeconds: 10}
		args := strings.Join(buildRemuxArgsWithLeadingPictureDropV3(
			"/media/movie.mkv", "mp4", 10, false, 0, 0, false, false, 2, 2, 128, true, "aac", primer,
		), " ")
		if !strings.Contains(args, "-protocol_whitelist file,pipe -format_whitelist concat -f concat -safe 0 -i pipe:0") {
			t.Fatalf("remux primer args missing concat format_whitelist:\n%s", args)
		}
		if !strings.Contains(args, wantLocalGuard) {
			t.Fatalf("remux args missing %q:\n%s", wantLocalGuard, args)
		}
		list := primer.concatList()
		if !strings.Contains(list, "option protocol_whitelist file\noption format_whitelist "+wl+"\n") {
			t.Fatalf("remux primer concat list missing entry whitelist:\n%s", list)
		}
	})

	t.Run("audiobook HLS concat args and list", func(t *testing.T) {
		dir := t.TempDir()
		opts := TranscodeOpts{
			OutputDir: dir, TargetCodecAudio: "aac", SegmentDuration: 6,
			AudiobookFiles: []AudiobookFile{{Path: "/media/part1.mp3", Duration: 10}},
		}
		args := strings.Join(buildAudiobookHLSArgs(opts), " ")
		if !strings.Contains(args, "-protocol_whitelist file -format_whitelist concat -f concat -safe 0 -i ") {
			t.Fatalf("buildAudiobookHLSArgs() missing concat format_whitelist:\n%s", args)
		}
		if err := writeAudiobookConcatList(opts); err != nil {
			t.Fatal(err)
		}
		list, err := os.ReadFile(filepath.Join(dir, audiobookConcatListName))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(list), "option protocol_whitelist file\noption format_whitelist "+wl+"\n") {
			t.Fatalf("audiobook concat list missing entry whitelist:\n%s", list)
		}
	})

	t.Run("streamExtractArgs local media and extracted sup", func(t *testing.T) {
		mediaArgs := strings.Join(streamExtractArgs(StreamExtractOpts{
			InputPath: "/media/movie.mkv", SourceCodec: "subrip",
		}), " ")
		if !strings.Contains(mediaArgs, wantLocalGuard) {
			t.Fatalf("streamExtractArgs(media) missing %q:\n%s", wantLocalGuard, mediaArgs)
		}
		supArgs := strings.Join(streamExtractArgs(StreamExtractOpts{
			InputPath: "/cache/track.sup", SourceCodec: "hdmv_pgs_subtitle", InputIsExtractedSup: true,
		}), " ")
		if !strings.Contains(supArgs, "-protocol_whitelist file -format_whitelist sup -f sup -i /cache/track.sup") {
			t.Fatalf("streamExtractArgs(sup) missing sup whitelist:\n%s", supArgs)
		}
	})
}

// The libass subtitle burn-in fallback opens subtitle-source.media outside
// FFmpeg's -format_whitelist, so prepareSubtitleFilterInput must refuse a DASH
// manifest disguised as a media file before leaving an alias behind.
func TestPrepareSubtitleFilterInputRefusesDisguisedDASHManifest(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	dir := t.TempDir()
	secretSRT := filepath.Join(dir, "secret.srt")
	if err := os.WriteFile(secretSRT, []byte("1\n00:00:00,000 --> 00:00:05,000\nSECRET_BURNIN_TOKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretMP4 := filepath.Join(dir, "secret.mp4")
	if out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-y",
		"-i", secretSRT, "-c:s", "mov_text", secretMP4).CombinedOutput(); err != nil {
		t.Fatalf("mux target mp4: %v: %s", err, out)
	}
	mpd := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
     xmlns="urn:mpeg:dash:schema:mpd:2011"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011"
     type="static" mediaPresentationDuration="PT5S" minBufferTime="PT1S">
  <Period>
    <AdaptationSet mimeType="application/mp4" contentType="text">
      <Representation id="1" bandwidth="1000">
        <BaseURL>file://%s</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>
`, secretMP4)
	disguised := filepath.Join(dir, "disguised.mkv")
	if err := os.WriteFile(disguised, []byte(mpd), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	opts := TranscodeOpts{
		InputPath: disguised, OutputDir: outDir, FFmpegPath: ffmpeg,
		SubtitleBurnIn: true, SubtitleTrackIndex: 0, SubtitleCodec: "subrip",
	}
	if err := prepareSubtitleFilterInput(t.Context(), &opts); err == nil {
		t.Fatalf("prepareSubtitleFilterInput() accepted disguised DASH manifest (alias=%q)", opts.subtitleFilterInputPath)
	}
	if _, err := os.Lstat(filepath.Join(outDir, subtitleFilterAliasName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subtitle filter alias was left behind after refusal (%v)", err)
	}
}
