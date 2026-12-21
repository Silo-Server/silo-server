package playback

import (
	"context"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// qsvSubtitleScale normally describes OpenCL support. The A310 can
// use a partial VAAPI resize when the OpenCL transfer is unavailable.
const qsvSubtitleVAAPI uint8 = 3

// The A310 moves a quarter as many pixels when it halves each dimension
// before the download. Finish in software to keep fine detail at 720p.
const arcSubtitleScaleFilter = "scale_vaapi=w=1920:h=1080:format=nv12:mode=hq,hwdownload,format=nv12,format=yuv420p,scale=1280:720:flags=lanczos"

func qsvSubtitleScaleFilter(format string, width, height int) string {
	return fmt.Sprintf("scale_vaapi=format=%s,hwmap=derive_device=opencl:mode=read,%s=w=%d:h=%d:algo=lanczos:format=nv12,hwdownload,format=nv12",
		format, siloScaleOpenCLFilterName, width, height)
}

// Scaling before download keeps concurrent caption jobs from transferring
// full 4K pictures on the Arc A310. Integrated GPUs can stall under that load.
func arcSubtitleScale(opts TranscodeOpts, device string, height int) bool {
	return opts.SourceFrameRate > 0 && opts.SourceFrameRate <= 30 &&
		opts.SourceVideoWidth == 3840 && opts.SourceVideoHeight == 2160 && height == 720 &&
		normalizeCodecV3(opts.SourceVideoCodec) == transcodeCodecH264 && effectiveTargetVideoCodec(opts) == transcodeCodecH264 &&
		isArcA310(device)
}

func qsvSubtitleScaleCapability(ctx context.Context, bin string, opts TranscodeOpts) (scale uint8, singleThread bool) {
	_, height, ok := sdrTextDownscaleSize(opts)
	if !ok || opts.SourceVideoHeight < 2*height {
		return sdrCapNo, false
	}
	device := PickRenderDevice(opts.HWDevice)
	active := hwDeviceActiveCount(device) // Includes this launch.
	arc := active <= 4 && arcSubtitleScale(opts, device, height)
	if device == "" || (active > 1 && !arc) {
		return sdrCapNo, false
	}
	// Check the transfer and download on this driver, not just the listing.
	format := tonemap.SurfaceDownloadPixelFormat(opts.SourceVideoBitDepth)
	if ffmpegHasCachedFilter(ctx, bin, siloScaleOpenCLFilterName) &&
		probeQSVSubtitleScale(ctx, bin, device, format, true) {
		return sdrCapYes, arc
	}
	if arc && ctx.Err() == nil && ffmpegHasCachedFilter(ctx, bin, "scale_vaapi") &&
		probeQSVSubtitleScale(ctx, bin, device, format, false) {
		return qsvSubtitleVAAPI, true
	}
	return sdrCapNo, false
}

func probeQSVSubtitleScale(ctx context.Context, bin, device, format string, openCL bool) bool {
	key := "qsv:subtitle_scale:" + format
	if !openCL {
		key = "qsv:subtitle_vaapi"
	}
	probe := hwBackendProbe{
		commandCount: 1,
		run: func(probeCtx context.Context, path, dev string, timeout time.Duration) hwProbeResult {
			args := []string{ffmpegFlagHideBanner, ffmpegFlagLogLevel, ffmpegLogLevelError}
			args = append(args, tonemap.QSVInitDeviceArgs(dev)...)
			source, filter := "color=s=3840x2160:d=0.04", arcSubtitleScaleFilter
			if openCL {
				args = append(args, "-init_hw_device", "opencl=ocl@va")
				source, filter = "color=s=256x128:d=0.04", qsvSubtitleScaleFilter(format, 128, 64)
			}
			args = append(args, "-filter_hw_device", "va",
				"-f", ffmpegInputFormatLavfiV3, "-i", source,
				videoFilterOption, "format="+format+",hwupload,"+filter,
				"-an", ffmpegVideoFramesArg, "1", "-f", ffmpegNullMuxer, "-")
			output, err := runFFmpegProbe(probeCtx, timeout, path, args...)
			if err != nil {
				return hwProbeResult{reason: FormatFFmpegProbeFailure(err, output)}
			}
			return hwProbeResult{available: true}
		},
	}
	available, _ := cachedHardwareProbeContext(ctx, key, bin, device, probe)
	return available
}
