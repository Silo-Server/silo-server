package playback

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func withHardwareDeinterlaceStub(t *testing.T, fn func(context.Context, string, string, string, int) string) {
	t.Helper()
	previous := hardwareDeinterlaceFilter
	hardwareDeinterlaceFilter = fn
	t.Cleanup(func() { hardwareDeinterlaceFilter = previous })
}

type hardwareDeinterlaceGraphCase struct {
	name     string
	opts     TranscodeOpts
	hwFilter string
	// noOverlayCUDA reports overlay_cuda as unavailable, so NVENC bitmap
	// burn-in takes the CPU composite.
	noOverlayCUDA bool
	want          []string
	forbid        []string
}

var hardwareDeinterlaceGraphCases = []hardwareDeinterlaceGraphCase{
	{
		name: "NVENC scale uses bwdif_cuda",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-bwdif",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC, TargetResolution: "720p",
		},
		hwFilter: cudaBWDIFDeinterlaceFilter,
		want:     []string{"-vf bwdif_cuda=mode=send_frame:deint=interlaced,scale_cuda=w=-2:h=720:interp_algo=lanczos:format=nv12"},
		forbid:   []string{"hwdownload", "bwdif=mode="},
	},
	{
		name: "NVENC source size uses bwdif_cuda before format-only scale_cuda",
		opts: TranscodeOpts{
			InputPath: "/media/480i.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-nosize",
			SourceVideoCodec: "mpeg2video", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC,
		},
		hwFilter: cudaBWDIFDeinterlaceFilter,
		want:     []string{"-vf bwdif_cuda=mode=send_frame:deint=interlaced,scale_cuda=format=nv12"},
		forbid:   []string{"hwdownload"},
	},
	{
		name: "NVENC falls back to yadif_cuda when bwdif_cuda unavailable",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-yadif",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC, TargetResolution: "720p",
		},
		hwFilter: cudaYADIFDeinterlaceFilter,
		want:     []string{"-vf yadif_cuda=mode=send_frame:deint=interlaced,scale_cuda=w=-2:h=720:interp_algo=lanczos:format=nv12"},
		forbid:   []string{"bwdif_cuda", "hwdownload"},
	},
	{
		name: "NVENC omits hardware deinterlace cleanly when neither CUDA filter works",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-none",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC, TargetResolution: "720p",
		},
		hwFilter: "",
		want:     []string{"-vf scale_cuda=w=-2:h=720:interp_algo=lanczos:format=nv12"},
		forbid:   []string{"bwdif_cuda", "yadif_cuda", "bwdif=mode=", "hwdownload"},
	},
	{
		// overlay_cuda keeps the frames on the GPU, so the CUDA deinterlacer
		// runs ahead of the scale_cuda conversion the overlay needs.
		name: "NVENC VobSub burn-in on overlay_cuda runs bwdif_cuda before scale_cuda",
		opts: TranscodeOpts{
			InputPath: "/media/dvd.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-vobsub",
			SourceVideoCodec: "mpeg2video", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC, SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		hwFilter: cudaBWDIFDeinterlaceFilter,
		want:     []string{"-filter_complex [0:v:0]bwdif_cuda=mode=send_frame:deint=interlaced[vdeint];[vdeint]scale_cuda=format=yuv420p[vmain];"},
		forbid:   []string{"hwdownload", "bwdif=mode"},
	},
	{
		// No CUDA deinterlacer passed, and the overlay_cuda graph has no
		// download for CPU bwdif to follow, so the CPU composite deinterlaces.
		name: "NVENC VobSub burn-in without a CUDA deinterlacer takes the CPU composite",
		opts: TranscodeOpts{
			InputPath: "/media/dvd.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-vobsub-nodeint",
			SourceVideoCodec: "mpeg2video", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC, SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		hwFilter: "",
		want:     []string{"-filter_complex [0:v:0]hwdownload,format=nv12,format=yuv420p,bwdif=mode=send_frame:deint=interlaced[vmain];"},
		forbid:   []string{"overlay_cuda", "bwdif_cuda"},
	},
	{
		// A progressive source needs no deinterlacer and keeps overlay_cuda.
		name: "NVENC VobSub burn-in on a progressive source keeps overlay_cuda without a CUDA deinterlacer",
		opts: TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-vobsub-progressive",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SourceVideoProgressive: true,
			HWAccel: transcodeHWNVENC, SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		hwFilter: "",
		want:     []string{"-filter_complex [0:v:0]scale_cuda=format=yuv420p[vmain];", "overlay_cuda=eof_action=pass"},
		forbid:   []string{"hwdownload", "bwdif"},
	},
	{
		name: "NVENC VobSub burn-in without overlay_cuda runs CPU bwdif after hwdownload",
		opts: TranscodeOpts{
			InputPath: "/media/dvd.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-vobsub-cpu",
			SourceVideoCodec: "mpeg2video", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC, SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "dvd_subtitle",
		},
		hwFilter:      cudaBWDIFDeinterlaceFilter,
		noOverlayCUDA: true,
		want:          []string{"-filter_complex [0:v:0]hwdownload,format=nv12,format=yuv420p,bwdif=mode=send_frame:deint=interlaced[vmain];[vmain][0:s:1]overlay=eof_action=pass,format=nv12,hwupload_cuda[vout]"},
		forbid:        []string{"bwdif_cuda", "yadif_cuda"},
	},
	{
		name: "QSV source size uses deinterlace_vaapi before scale_vaapi and hwmap",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-qsv-nosize",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWQSV,
		},
		hwFilter: vaapiDeinterlaceFilter,
		want:     []string{"-vf deinterlace_vaapi=rate=frame:auto=1,scale_vaapi=format=nv12:mode=hq:extra_hw_frames=24,hwmap=derive_device=qsv,format=qsv"},
		forbid:   []string{"hwdownload", "bwdif"},
	},
	{
		name: "QSV omits deinterlace_vaapi cleanly when unsupported",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-qsv-none",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWQSV, TargetResolution: "720p",
		},
		hwFilter: "",
		want:     []string{"-vf scale_vaapi=w=-2:h=720:format=nv12:mode=hq:extra_hw_frames=24,hwmap=derive_device=qsv,format=qsv"},
		forbid:   []string{"deinterlace_vaapi", "bwdif", "hwdownload"},
	},
	{
		name: "QSV skips deinterlace_vaapi on a progressive source",
		opts: TranscodeOpts{
			InputPath: "/media/1080p.mkv", OutputDir: "/tmp/out", SessionID: "s-qsv-progressive",
			SourceVideoCodec: "h264", SourceVideoProgressive: true, TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWQSV, TargetResolution: "720p",
		},
		hwFilter: vaapiDeinterlaceFilter,
		want:     []string{"-vf vpp_qsv=w=trunc(oh*a/2+0.5)*2:h=720:format=nv12:scale_mode=ve:async_depth=2"},
		forbid:   []string{"deinterlace_vaapi", "bwdif", "hwdownload"},
	},
	{
		name: "NVENC skips bwdif_cuda on a progressive source",
		opts: TranscodeOpts{
			InputPath: "/media/1080p.mkv", OutputDir: "/tmp/out", SessionID: "s-nvenc-progressive",
			SourceVideoCodec: "h264", SourceVideoProgressive: true, TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWNVENC, TargetResolution: "720p",
		},
		hwFilter: cudaBWDIFDeinterlaceFilter,
		want:     []string{"-vf scale_cuda=w=-2:h=720:interp_algo=lanczos:format=nv12"},
		forbid:   []string{"bwdif_cuda", "hwdownload"},
	},
	{
		name: "VAAPI bitmap burn-in omits deinterlace_vaapi cleanly when unsupported",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-vaapi-pgs-none",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWVAAPI, TargetResolution: "720p",
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		hwFilter: "",
		want: []string{"-filter_complex [0:v:0]scale_vaapi=w=-2:h=720:format=nv12,split=3[bsmain][bsref1][bsref2];" +
			gpuPGSFitSubgraph(1, vaapiBitmapSubtitleUploadFilter) +
			"[bsmain][sub]overlay_vaapi=eof_action=pass,scale_vaapi=format=nv12[vout]"},
		forbid: []string{"deinterlace_vaapi", "bwdif", "hwdownload"},
	},
	{
		name: "VAAPI text burn-in falls back to CPU bwdif after hwdownload when deinterlace_vaapi unsupported",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-vaapi-srt-none",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWVAAPI, TargetResolution: "720p",
			SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		hwFilter: "",
		want:     []string{"-vf hwdownload,format=nv12,format=yuv420p,bwdif=mode=send_frame:deint=interlaced,scale=-2:720,subtitles=filename='/media/1080i.mkv':si=0,format=nv12,hwupload"},
		forbid:   []string{"deinterlace_vaapi"},
	},
	{
		name: "QSV text burn-in falls back to CPU bwdif after hwdownload when deinterlace_vaapi unsupported",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-qsv-srt-none",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWQSV, TargetResolution: "720p",
			SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		hwFilter: "",
		want:     []string{"-vf hwdownload,format=nv12,format=yuv420p,bwdif=mode=send_frame:deint=interlaced,scale=-2:720,subtitles=filename='/media/1080i.mkv':si=0,format=nv12,hwupload,hwmap=derive_device=qsv,format=qsv"},
		forbid:   []string{"deinterlace_vaapi"},
	},
	{
		name: "QSV gpuDecodeFailed switches from deinterlace_vaapi to CPU bwdif",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-qsv-reinit",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWQSV, TargetResolution: "720p",
			gpuDecodeFailed: true, hwDeinterlaceFilter: vaapiDeinterlaceFilter, hwDeinterlaceResolved: true,
		},
		hwFilter: vaapiDeinterlaceFilter,
		want:     []string{"-vf bwdif=mode=send_frame:deint=interlaced,scale=-2:720,format=nv12,hwupload,hwmap=derive_device=qsv,format=qsv"},
		forbid:   []string{"deinterlace_vaapi", "-hwaccel vaapi"},
	},
	{
		name: "VideoToolbox SDR at source size deinterlaces on CPU frames",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-vt-nosize",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWVideoToolbox, TargetBitrateKbps: 6000,
		},
		want:   []string{"-hwaccel videotoolbox", "-vf bwdif=mode=send_frame:deint=interlaced", "-c:v h264_videotoolbox"},
		forbid: []string{"-hwaccel_output_format", "deinterlace_vaapi", "bwdif_cuda"},
	},
	{
		name: "VideoToolbox SDR text burn-in deinterlaces before scale and libass",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-vt-srt",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWVideoToolbox, TargetResolution: "720p", TargetBitrateKbps: 2000,
			SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		},
		want:   []string{"-vf bwdif=mode=send_frame:deint=interlaced,scale=-2:720,subtitles=filename='/media/1080i.mkv':si=0"},
		forbid: []string{"hwdownload", "hwupload"},
	},
	{
		name: "VideoToolbox SDR bitmap burn-in deinterlaces before PGS composite",
		opts: TranscodeOpts{
			InputPath: "/media/1080i.mkv", OutputDir: "/tmp/out", SessionID: "s-vt-pgs",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: transcodeHWVideoToolbox, TargetResolution: "720p", TargetBitrateKbps: 2000,
			SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		},
		want:   []string{"-filter_complex [0:v:0]bwdif=mode=send_frame:deint=interlaced[vdeint];[vdeint]scale=-2:720[vmain];" + pgsComposite(1) + "[vout]"},
		forbid: []string{"hwdownload", "hwupload"},
	},
	{
		name: "hardware tone-map graphs keep frozen filter chain without deinterlacer",
		opts: TranscodeOpts{
			InputPath: "/media/4k-hdr.mkv", OutputDir: "/tmp/out", SessionID: "s-hdr-qsv",
			SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
			HWAccel: transcodeHWQSV, ToneMapPolicy: tonemap.PolicyHardwareOnly,
			ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ,
			ToneMapFilter: tonemap.HardwareFilterOpenCL, ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
		},
		hwFilter: vaapiDeinterlaceFilter,
		want:     []string{"tonemap_opencl", "scale_vaapi=w=-2:h=1080:format=p010"},
		forbid:   []string{"deinterlace_vaapi", "bwdif"},
	},
}

func TestHardwareDeinterlaceGraphsAndFallbacks(t *testing.T) {
	for _, tc := range hardwareDeinterlaceGraphCases {
		t.Run(tc.name, func(t *testing.T) {
			withHardwareDeinterlaceStub(t, func(context.Context, string, string, string, int) string {
				return tc.hwFilter
			})
			if tc.noOverlayCUDA {
				prevOverlay := overlayCUDASupported
				overlayCUDASupported = func(context.Context, string, string) bool { return false }
				t.Cleanup(func() { overlayCUDASupported = prevOverlay })
			}
			opts := tc.opts
			if opts.HWAccel == transcodeHWVideoToolbox {
				opts.FFmpegPath = videoToolboxTestFFmpeg(t)
			}
			for _, builder := range []struct {
				label string
				args  []string
			}{
				{label: "HLS", args: buildFFmpegArgs(opts)},
				{label: "PrepareFile", args: buildPrepareFileArgs(opts, "/tmp/out.mp4")},
			} {
				joined := strings.Join(builder.args, " ")
				for _, want := range tc.want {
					if !strings.Contains(joined, want) {
						t.Errorf("%s args missing %q:\n%s", builder.label, want, joined)
					}
				}
				for _, forbid := range tc.forbid {
					if strings.Contains(joined, forbid) {
						t.Errorf("%s args contain forbidden %q:\n%s", builder.label, forbid, joined)
					}
				}
			}
		})
	}
}

type fakeDeinterlaceProbe struct {
	filters     []string
	failFilters []string
	failPixFmts []string
	hang        bool
}

func writeFakeDeinterlaceFFmpeg(t *testing.T, cfg fakeDeinterlaceProbe) fakeFFmpegBinary {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ffmpeg")
	logPath := filepath.Join(dir, "probe.log")

	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	fmt.Fprintf(&b, "printf '%%s\\n' \"$*\" >> %q\n", logPath)
	if cfg.hang {
		b.WriteString("exec sleep 2147483647\n")
	}
	b.WriteString("case \"$*\" in\n")
	b.WriteString("  *-filters*)\n")
	for _, f := range cfg.filters {
		fmt.Fprintf(&b, "    echo ' T.. %s V->V fake filter'\n", f)
	}
	b.WriteString("    exit 0 ;;\n")
	b.WriteString("esac\n")
	for _, failPix := range cfg.failPixFmts {
		fmt.Fprintf(&b, "case \"$*\" in *format=%s*) echo 'unsupported surface format %s' >&2; exit 1 ;; esac\n", failPix, failPix)
	}
	for _, failFilter := range cfg.failFilters {
		fmt.Fprintf(&b, "case \"$*\" in *%s*) echo 'driver rejected %s' >&2; exit 1 ;; esac\n", failFilter, failFilter)
	}
	b.WriteString("exit 0\n")

	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	return fakeFFmpegBinary{path: path, logPath: logPath}
}

func TestProbeHardwareDeinterlaceFilterNVENCFallbackOrder(t *testing.T) {
	tests := []struct {
		name      string
		cfg       fakeDeinterlaceProbe
		device    string
		bitDepth  int
		want      string
		wantSmoke string
	}{
		{
			name:      "prefers bwdif_cuda when both are present",
			cfg:       fakeDeinterlaceProbe{filters: []string{"bwdif_cuda", "yadif_cuda"}},
			device:    "1",
			bitDepth:  8,
			want:      cudaBWDIFDeinterlaceFilter,
			wantSmoke: "-init_hw_device cuda=cu:1 -filter_hw_device cu -f lavfi -i testsrc2=size=640x360:rate=24 -vf setfield=tff,format=nv12,hwupload,bwdif_cuda=mode=send_frame:deint=interlaced,scale_cuda=w=320:h=180:format=nv12,hwdownload,format=nv12 -frames:v 3",
		},
		{
			name:      "falls back to yadif_cuda when bwdif_cuda missing from listing",
			cfg:       fakeDeinterlaceProbe{filters: []string{"yadif_cuda"}},
			bitDepth:  8,
			want:      cudaYADIFDeinterlaceFilter,
			wantSmoke: "-init_hw_device cuda=cu -filter_hw_device cu -f lavfi -i testsrc2=size=640x360:rate=24 -vf setfield=tff,format=nv12,hwupload,yadif_cuda=mode=send_frame:deint=interlaced,scale_cuda=w=320:h=180:format=nv12,hwdownload,format=nv12 -frames:v 3",
		},
		{
			name:      "falls back to yadif_cuda when bwdif_cuda smoke fails on driver",
			cfg:       fakeDeinterlaceProbe{filters: []string{"bwdif_cuda", "yadif_cuda"}, failFilters: []string{"bwdif_cuda"}},
			bitDepth:  10,
			want:      cudaYADIFDeinterlaceFilter,
			wantSmoke: "format=p010le,hwupload,yadif_cuda=mode=send_frame:deint=interlaced",
		},
		{
			name: "returns empty cleanly when neither CUDA filter is available",
			cfg:  fakeDeinterlaceProbe{filters: []string{"scale_cuda"}},
			want: "",
		},
		{
			name: "returns empty cleanly when both CUDA filter smokes fail",
			cfg:  fakeDeinterlaceProbe{filters: []string{"bwdif_cuda", "yadif_cuda"}, failFilters: []string{"bwdif_cuda", "yadif_cuda"}},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupHWAccelTest(t)
			ffmpeg := writeFakeDeinterlaceFFmpeg(t, tc.cfg)
			got := probeHardwareDeinterlaceFilter(context.Background(), ffmpeg.path, transcodeHWNVENC, tc.device, tc.bitDepth)
			if got != tc.want {
				t.Fatalf("probeHardwareDeinterlaceFilter() = %q, want %q", got, tc.want)
			}
			if tc.wantSmoke != "" {
				logData := fakeFFmpegLog(t, ffmpeg)
				if !strings.Contains(logData, tc.wantSmoke) {
					t.Fatalf("smoke log missing %q:\n%s", tc.wantSmoke, logData)
				}
			}
		})
	}
}

func TestProbeHardwareDeinterlaceFilterVAAPIAndQSVDepthAndCache(t *testing.T) {
	setupHWAccelTest(t)
	// Driver accepts 8-bit NV12 deinterlace_vaapi but rejects 10-bit P010.
	ffmpeg := writeFakeDeinterlaceFFmpeg(t, fakeDeinterlaceProbe{
		filters:     []string{"deinterlace_vaapi"},
		failPixFmts: []string{"p010le"},
	})
	dev := "/dev/dri/renderD128"

	// VAAPI 8-bit succeeds and caches.
	if got := probeHardwareDeinterlaceFilter(context.Background(), ffmpeg.path, transcodeHWVAAPI, dev, 8); got != vaapiDeinterlaceFilter {
		t.Fatalf("VAAPI 8-bit = %q, want %q", got, vaapiDeinterlaceFilter)
	}
	callsAfterVAAPI := strings.Count(fakeFFmpegLog(t, ffmpeg), "\n")
	if callsAfterVAAPI != 2 {
		t.Fatalf("VAAPI 8-bit command count = %d, want 2 (-filters + smoke)", callsAfterVAAPI)
	}

	// QSV 8-bit on the same device reuses the cached VAAPI verdict (0 extra execs).
	if got := probeHardwareDeinterlaceFilter(context.Background(), ffmpeg.path, transcodeHWQSV, dev, 8); got != vaapiDeinterlaceFilter {
		t.Fatalf("QSV 8-bit = %q, want %q", got, vaapiDeinterlaceFilter)
	}
	if callsAfterQSV := strings.Count(fakeFFmpegLog(t, ffmpeg), "\n"); callsAfterQSV != callsAfterVAAPI {
		t.Fatalf("QSV 8-bit ran %d extra probe commands; want cache reuse", callsAfterQSV-callsAfterVAAPI)
	}

	// 10-bit source probes p010le separately and degrades cleanly to "" without breaking 8-bit.
	if got := probeHardwareDeinterlaceFilter(context.Background(), ffmpeg.path, transcodeHWQSV, dev, 10); got != "" {
		t.Fatalf("QSV 10-bit = %q, want empty when driver rejects p010le", got)
	}
	if got := probeHardwareDeinterlaceFilter(context.Background(), ffmpeg.path, transcodeHWVAAPI, dev, 8); got != vaapiDeinterlaceFilter {
		t.Fatalf("VAAPI 8-bit after 10-bit miss = %q, want %q", got, vaapiDeinterlaceFilter)
	}

	// InvalidateHWProbeCache forces a fresh probe on the next lookup.
	InvalidateHWProbeCache()
	callsBeforeInvalidation := strings.Count(fakeFFmpegLog(t, ffmpeg), "\n")
	if got := probeHardwareDeinterlaceFilter(context.Background(), ffmpeg.path, transcodeHWVAAPI, dev, 8); got != vaapiDeinterlaceFilter {
		t.Fatalf("VAAPI 8-bit after invalidation = %q, want %q", got, vaapiDeinterlaceFilter)
	}
	if callsAfterInvalidation := strings.Count(fakeFFmpegLog(t, ffmpeg), "\n"); callsAfterInvalidation <= callsBeforeInvalidation {
		t.Fatalf("InvalidateHWProbeCache did not drop the cached deinterlace probe")
	}
}

func TestResolveHardwareDeinterlaceHonorsContextCancellation(t *testing.T) {
	setupHWAccelTest(t)
	withHardwareDeinterlaceStub(t, probeHardwareDeinterlaceFilter)
	ffmpeg := writeFakeDeinterlaceFFmpeg(t, fakeDeinterlaceProbe{hang: true})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	started := time.Now()
	resolved, err := resolveHardwareDeinterlace(ctx, TranscodeOpts{
		FFmpegPath:       ffmpeg.path,
		HWAccel:          transcodeHWNVENC,
		TargetCodecVideo: "h264",
	})
	if err == nil || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("resolveHardwareDeinterlace() err = %v (ctx=%v), want deadline exceeded", err, ctx.Err())
	}
	if resolved.hwDeinterlaceFilter != "" || resolved.hwDeinterlaceResolved {
		t.Fatalf("canceled resolve recorded filter=%q resolved=%v", resolved.hwDeinterlaceFilter, resolved.hwDeinterlaceResolved)
	}
	if elapsed := time.Since(started); elapsed >= 180*time.Millisecond {
		t.Fatalf("canceled probe took %s, want less than command timeout", elapsed)
	}
}

func TestResolveHardwareDeinterlaceSkipsUnneededCases(t *testing.T) {
	probed := false
	withHardwareDeinterlaceStub(t, func(context.Context, string, string, string, int) string {
		probed = true
		return cudaBWDIFDeinterlaceFilter
	})

	for _, tc := range []struct {
		name          string
		noOverlayCUDA bool
		opts          TranscodeOpts
	}{
		{name: "copy video", opts: TranscodeOpts{HWAccel: transcodeHWNVENC, TargetCodecVideo: "copy"}},
		{name: "software decode", opts: TranscodeOpts{HWAccel: transcodeHWQSV, TargetCodecVideo: "h264", SoftwareVideoDecode: true}},
		{name: "software backend", opts: TranscodeOpts{HWAccel: transcodeHWNone, TargetCodecVideo: "h264"}},
		{name: "VideoToolbox SDR", opts: TranscodeOpts{HWAccel: transcodeHWVideoToolbox, TargetCodecVideo: "h264"}},
		{name: "hardware tone map", opts: TranscodeOpts{HWAccel: transcodeHWQSV, TargetCodecVideo: "h264", ToneMapMode: tonemap.ModeHardware}},
		{name: "NVENC text burn-in", opts: TranscodeOpts{HWAccel: transcodeHWNVENC, TargetCodecVideo: "h264", SubtitleBurnIn: true, SubtitleTrackIndex: 0, SubtitleCodec: "subrip"}},
		{name: "VAAPI progressive source", opts: TranscodeOpts{HWAccel: transcodeHWVAAPI, TargetCodecVideo: "h264", SourceVideoProgressive: true}},
		{name: "QSV progressive source", opts: TranscodeOpts{HWAccel: transcodeHWQSV, TargetCodecVideo: "h264", SourceVideoProgressive: true}},
		{name: "NVENC bitmap burn-in without overlay_cuda", noOverlayCUDA: true, opts: TranscodeOpts{HWAccel: transcodeHWNVENC, TargetCodecVideo: "h264", SubtitleBurnIn: true, SubtitleTrackIndex: 0, SubtitleCodec: "hdmv_pgs_subtitle"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noOverlayCUDA {
				prevOverlay := overlayCUDASupported
				overlayCUDASupported = func(context.Context, string, string) bool { return false }
				t.Cleanup(func() { overlayCUDASupported = prevOverlay })
			}
			probed = false
			resolved, err := resolveHardwareDeinterlace(context.Background(), tc.opts)
			if err != nil {
				t.Fatalf("resolveHardwareDeinterlace() error = %v", err)
			}
			if probed {
				t.Fatal("unexpected hardware deinterlace probe")
			}
			if resolved.hwDeinterlaceFilter != "" || resolved.hwDeinterlaceResolved {
				t.Fatalf("resolved = (%q, %v), want empty/false", resolved.hwDeinterlaceFilter, resolved.hwDeinterlaceResolved)
			}
		})
	}
}
