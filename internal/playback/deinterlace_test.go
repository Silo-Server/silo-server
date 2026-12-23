package playback

import (
	"context"
	"strings"
	"testing"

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
