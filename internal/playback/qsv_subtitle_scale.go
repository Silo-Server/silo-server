package playback

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// qsvSubtitleScale normally describes OpenCL support. The A310 can
// use a partial VAAPI resize when sharing a device or without OpenCL.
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
	codec := normalizeCodecV3(opts.SourceVideoCodec)
	return opts.SourceFrameRate > 0 && opts.SourceFrameRate <= 30 &&
		opts.SourceVideoWidth == 3840 && opts.SourceVideoHeight == 2160 && height == 720 &&
		(codec == transcodeCodecH264 || codec == transcodeCodecHEVC && opts.SourceVideoBitDepth == 10) &&
		effectiveTargetVideoCodec(opts) == transcodeCodecH264 && isArcA310(device)
}

func qsvSubtitleScaleCapability(ctx context.Context, bin string, opts TranscodeOpts) (scale uint8, singleThread bool, images *qsvSubtitleImages) {
	width, height, ok := sdrTextDownscaleSize(opts)
	if !ok || opts.SourceVideoHeight < 2*height {
		return sdrCapNo, false, nil
	}
	device := PickRenderDevice(opts.HWDevice)
	active := hwDeviceActiveCount(device) // Includes this launch.
	arc := active <= 4 && arcSubtitleScale(opts, device, height)
	if device == "" || (active > 1 && !arc) {
		return sdrCapNo, false, nil
	}
	// Check the transfer and download on this driver, not just the listing.
	format := tonemap.SurfaceDownloadPixelFormat(opts.SourceVideoBitDepth)
	// Simultaneous OpenCL transfers of 4K P010 frames can stall on the A310.
	// Keep OpenCL for a single job and for shared AVC inputs.
	arcAVC := arc && opts.SourceVideoBitDepth == 8
	if (active <= 1 || arcAVC) && ffmpegHasCachedFilter(ctx, bin, siloScaleOpenCLFilterName) {
		result := probeQSVSubtitleScale(ctx, bin, device, format, true)
		if result.available && result.qsvImages.accepts(width, opts.SourceVideoHeight) {
			return sdrCapYes, arcAVC, result.qsvImages
		}
	}
	if arc && ctx.Err() == nil && ffmpegHasCachedFilter(ctx, bin, "scale_vaapi") &&
		probeQSVSubtitleScale(ctx, bin, device, format, false).available {
		return qsvSubtitleVAAPI, true, nil
	}
	return sdrCapNo, false, nil
}

func probeQSVSubtitleScale(ctx context.Context, bin, device, format string, openCL bool) hwProbeResult {
	key := "qsv:subtitle_scale:" + format
	if !openCL {
		key = "qsv:subtitle_vaapi:" + format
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
			if openCL {
				return hwProbeResult{available: true, qsvImages: &qsvSubtitleImages{}}
			}
			return hwProbeResult{available: true}
		},
	}
	return hardwareProbeVerdict(ctx, key, bin, device, probe)
}

// OpenCL scales horizontally into an image at output width by input
// height. A small successful probe cannot cover every allocation. Keep
// one recent failure per probe so a different size can still use the GPU.
// An old process can only affect the probe that chose its filter.
type qsvSubtitleImages struct {
	last atomic.Pointer[qsvImageFailure]
}

type qsvImageFailure struct {
	width, height int
	until         time.Time
}

func (images *qsvSubtitleImages) accepts(width, height int) bool {
	last := images.last.Load()
	return last == nil || last.width != width || last.height != height || !hwProbeNow().Before(last.until)
}

func (images *qsvSubtitleImages) recordFailure(opts TranscodeOpts, stderr string) {
	if !strings.Contains(stderr, "silo_scale_opencl: alloc horiz_y_img failed:") &&
		!strings.Contains(stderr, "silo_scale_opencl: alloc horiz_uv_img failed:") {
		return
	}
	width, _, ok := sdrTextDownscaleSize(opts)
	if ok {
		images.last.Store(&qsvImageFailure{width: width, height: opts.SourceVideoHeight, until: time.Now().Add(hwProbeNegativeTTL)})
	}
}
