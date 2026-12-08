package playback

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// cpuDeinterlaceFilter deinterlaces frames in CPU memory that the decoder flags
// as interlaced and passes every other frame through untouched, one output
// frame per input frame, so progressive sources keep their pixels, frame rate
// and timestamps. Without it both fields of an interlaced frame are encoded
// into one picture that the output then labels progressive.
const cpuDeinterlaceFilter = "bwdif=mode=send_frame:deint=interlaced"

// Hardware deinterlace filter names and expressions for GPU-decoded streams.
// Each runs at frame rate, so progressive sources keep their frame rate. The
// CUDA filters emit one output frame per input frame and pass progressive
// frames through unchanged. deinterlace_vaapi copies progressive frames
// through VPP and holds back its reference frames, so each FFmpeg run loses
// that many frames at its start or end, so it runs only on sources the
// catalog flags interlaced or has no video track for.
const (
	cudaBWDIFDeinterlaceFilterName = "bwdif_cuda"
	cudaYADIFDeinterlaceFilterName = "yadif_cuda"
	vaapiDeinterlaceFilterName     = "deinterlace_vaapi"

	cudaBWDIFDeinterlaceFilter = cudaBWDIFDeinterlaceFilterName + "=mode=send_frame:deint=interlaced"
	cudaYADIFDeinterlaceFilter = cudaYADIFDeinterlaceFilterName + "=mode=send_frame:deint=interlaced"
	vaapiDeinterlaceFilter     = vaapiDeinterlaceFilterName + "=rate=frame:auto=1"

	// deinterlaceSmokeSource provides a multi-frame synthetic input for
	// hardware deinterlace probes. In its default motion-compensated mode,
	// deinterlace_vaapi buffers a reference frame and emits nothing on a
	// 1-frame input, so probing with 3 frames exercises the real driver path.
	deinterlaceSmokeSource = "testsrc2=size=640x360:rate=24"
)

// hardwareDeinterlaceFilter is the probe consulted to pick a GPU deinterlacer
// for a hardware-decoded SDR stream; tests replace it because they build
// arguments for fake FFmpeg paths.
var hardwareDeinterlaceFilter = probeHardwareDeinterlaceFilter

// defaultHardwareDeinterlaceFilterForTest models a modern FFmpeg build with
// bwdif_cuda and deinterlace_vaapi support for unit tests that construct args
// without a live GPU.
func defaultHardwareDeinterlaceFilterForTest(_ context.Context, _, hwAccel, _ string, _ int) string {
	switch hwAccel {
	case transcodeHWNVENC:
		return cudaBWDIFDeinterlaceFilter
	case transcodeHWVAAPI, transcodeHWQSV:
		return vaapiDeinterlaceFilter
	default:
		return ""
	}
}

// needsHardwareDeinterlaceProbe reports whether opts will run a GPU-side
// deinterlace filter on hardware-decoded frames.
//   - Copy video, tone-mapped graphs, CPU-decoded graphs, and SDR VideoToolbox
//     (which lands decoded frames in system memory) never use one.
//   - NVENC subtitle burn-in that downloads frames to CPU for libass or the
//     CPU overlay deinterlaces with CPU bwdif after hwdownload rather than
//     before it (see appendSDRDeinterlaceFilter). Bitmap burn-in composited
//     on CUDA with overlay_cuda keeps frames on the GPU and uses the CUDA
//     deinterlacer like any other GPU-only graph.
//   - VAAPI and QSV skip a source marked SourceVideoProgressive, because
//     deinterlace_vaapi is not free on progressive frames. The CUDA filters
//     are, so NVENC keeps them for sources whose field order the probe could
//     not read.
func needsHardwareDeinterlaceProbe(opts TranscodeOpts) bool {
	if strings.EqualFold(opts.TargetCodecVideo, "copy") || opts.ToneMapMode != "" || opts.SoftwareVideoDecode {
		return false
	}
	switch opts.HWAccel {
	case transcodeHWNVENC:
		return !opts.SubtitleBurnIn || opts.SubtitleTrackIndex < 0 || nvencGPUOverlayActive(opts) || nvencGPUTextSubtitleActive(opts)
	case transcodeHWVAAPI, transcodeHWQSV:
		return !opts.SourceVideoProgressive
	default:
		return false
	}
}

// resolveHardwareDeinterlace probes and records the GPU deinterlace filter for
// a hardware-decoded SDR transcode on the selected device. Derived on every
// start (never frozen into recipe cards or stream tokens) so nodes with
// different FFmpeg builds or drivers pick their own supported filter. Returns
// ctx.Err() only when the caller canceled ctx before launch; a missing or
// unsupported filter leaves hwDeinterlaceFilter empty so startup never fails.
func resolveHardwareDeinterlace(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
	opts.hwDeinterlaceFilter = ""
	opts.hwDeinterlaceResolved = false
	if !needsHardwareDeinterlaceProbe(opts) {
		return opts, nil
	}
	filter := hardwareDeinterlaceFilter(ctx, ResolveFFmpegPath(opts.FFmpegPath), opts.HWAccel, opts.HWDevice, opts.SourceVideoBitDepth)
	if err := ctx.Err(); err != nil {
		return opts, err
	}
	opts.hwDeinterlaceFilter = filter
	opts.hwDeinterlaceResolved = true
	return keepNVENCOverlayDeinterlaced(opts), nil
}

// keepNVENCOverlayDeinterlaced turns GPU subtitle compositing (overlay_cuda
// and silo_subtitles_cuda) off for an SDR source that may be interlaced when no
// CUDA deinterlacer passed its probe. Those GPU graphs never download, so CPU
// bwdif has nowhere to run in them; the CPU composite deinterlaces right after
// its download. Tone-mapped graphs never deinterlace and are left alone.
func keepNVENCOverlayDeinterlaced(opts TranscodeOpts) TranscodeOpts {
	if !opts.SourceVideoProgressive && needsHardwareDeinterlaceProbe(opts) && effectiveHardwareDeinterlaceFilter(opts) == "" {
		if opts.nvencOverlayCUDAState == nvencOverlayCUDAEnabled {
			opts.nvencOverlayCUDAState = nvencOverlayCUDADisabled
		}
		if opts.HWAccel == transcodeHWNVENC && opts.gpuTextSubtitleState == gpuTextSubtitleEnabled {
			opts.gpuTextSubtitleState = gpuTextSubtitleDisabled
		}
	}
	return opts
}

// effectiveHardwareDeinterlaceFilter returns the hardware deinterlace filter
// already resolved by resolveHardwareDeinterlace, or probes lazily when
// buildFFmpegArgs / buildPrepareFileArgs is invoked directly.
func effectiveHardwareDeinterlaceFilter(opts TranscodeOpts) string {
	if opts.hwDeinterlaceResolved {
		return opts.hwDeinterlaceFilter
	}
	if !needsHardwareDeinterlaceProbe(opts) {
		return ""
	}
	return hardwareDeinterlaceFilter(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts.HWAccel, opts.HWDevice, opts.SourceVideoBitDepth)
}

// probeHardwareDeinterlaceFilter checks FFmpeg's filter listing and runs a
// bounded synthetic smoke test on the selected GPU device and surface depth.
// Results share gpudetect's cache, singleflight coalescing, binary-identity
// invalidation, and HWProbesInFlight accounting.
func probeHardwareDeinterlaceFilter(ctx context.Context, ffmpegPath, hwAccel, hwDevice string, bitDepth int) string {
	if ctx == nil {
		ctx = context.Background()
	}
	pixFmt := tonemap.SurfaceDownloadPixelFormat(bitDepth)
	switch hwAccel {
	case transcodeHWNVENC:
		device := strings.TrimSpace(hwDevice)
		for _, candidate := range []struct {
			name   string
			filter string
		}{
			{cudaBWDIFDeinterlaceFilterName, cudaBWDIFDeinterlaceFilter},
			{cudaYADIFDeinterlaceFilterName, cudaYADIFDeinterlaceFilter},
		} {
			ok, reason := probeSingleHWDeinterlaceFilter(
				ctx,
				transcodeHWNVENC+":deinterlace:"+candidate.name+":"+pixFmt,
				ffmpegPath,
				device,
				candidate.name,
				cudaDeinterlaceSmokeArgs(device, pixFmt, candidate.filter),
			)
			if ctx.Err() != nil {
				return ""
			}
			if ok {
				return candidate.filter
			}
			slog.DebugContext(ctx, "CUDA hardware deinterlace filter unavailable",
				"filter", candidate.name, "pix_fmt", pixFmt, "device", device, "reason", reason)
		}
		return ""
	case transcodeHWVAAPI, transcodeHWQSV:
		// QSV decodes through VAAPI surfaces before hwmap=derive_device=qsv, so
		// QSV and VAAPI share the same VAAPI filter and per-device probe cache.
		device := PickRenderDevice(hwDevice)
		if device == "" {
			device = defaultRenderDevicePath
		}
		ok, reason := probeSingleHWDeinterlaceFilter(
			ctx,
			transcodeHWVAAPI+":deinterlace:"+pixFmt,
			ffmpegPath,
			device,
			vaapiDeinterlaceFilterName,
			vaapiDeinterlaceSmokeArgs(device, pixFmt),
		)
		if ctx.Err() != nil {
			return ""
		}
		if ok {
			return vaapiDeinterlaceFilter
		}
		slog.DebugContext(ctx, "VAAPI hardware deinterlace filter unavailable",
			"filter", vaapiDeinterlaceFilterName, "pix_fmt", pixFmt, "device", device, "reason", reason)
		return ""
	default:
		return ""
	}
}

func probeSingleHWDeinterlaceFilter(ctx context.Context, cacheBackend, ffmpegPath, device, filterName string, smokeArgs []string) (bool, string) {
	probe := hwBackendProbe{
		commandCount: 2,
		run: func(probeCtx context.Context, path, _ string, timeout time.Duration) hwProbeResult {
			filters, err := runFFmpegProbe(probeCtx, timeout, path, ffmpegFlagHideBanner, "-filters")
			if err != nil {
				return hwProbeResult{reason: "filters probe failed: " + FormatFFmpegProbeFailure(err, filters)}
			}
			if !tonemap.FilterListingHas(filters, filterName) {
				return hwProbeResult{reason: filterName + " filter unavailable"}
			}
			output, err := runFFmpegProbe(probeCtx, timeout, path, smokeArgs...)
			if err != nil {
				return hwProbeResult{reason: filterName + " smoke test failed: " + FormatFFmpegProbeFailure(err, output)}
			}
			return hwProbeResult{available: true}
		},
	}
	return cachedHardwareProbeContext(ctx, cacheBackend, ffmpegPath, device, probe)
}

// cudaDeinterlaceSmokeArgs exercises the CUDA deinterlace kernel on flagged
// interlaced frames of pixFmt without opening an NVENC encoder session.
// scale_cuda resizes into a fresh output frames context so hwdownload succeeds
// cleanly on every FFmpeg version.
func cudaDeinterlaceSmokeArgs(device, pixFmt, filter string) []string {
	cudaDevice := "cuda=" + nvencFilterDeviceAlias
	if trimmed := strings.TrimSpace(device); trimmed != "" {
		cudaDevice += ":" + trimmed
	}
	return []string{
		ffmpegFlagHideBanner,
		ffmpegFlagLogLevel, ffmpegLogLevelError,
		"-init_hw_device", cudaDevice,
		"-filter_hw_device", nvencFilterDeviceAlias,
		"-f", ffmpegInputFormatLavfiV3,
		"-i", deinterlaceSmokeSource,
		"-vf", fmt.Sprintf("setfield=tff,format=%s,hwupload,%s,scale_cuda=w=320:h=180:format=nv12,hwdownload,format=nv12", pixFmt, filter),
		ffmpegVideoFramesArg, "3",
		"-an",
		"-f", ffmpegNullMuxer,
		"-",
	}
}

// vaapiDeinterlaceSmokeArgs exercises deinterlace_vaapi on flagged interlaced
// frames of pixFmt on the selected VAAPI device without opening a video encoder
// session.
func vaapiDeinterlaceSmokeArgs(device, pixFmt string) []string {
	args := []string{
		ffmpegFlagHideBanner,
		ffmpegFlagLogLevel, ffmpegLogLevelError,
	}
	args = append(args, tonemap.VAAPIInitDeviceArgs(vaapiHWDeviceAlias, device)...)
	return append(args,
		"-filter_hw_device", vaapiHWDeviceAlias,
		"-f", ffmpegInputFormatLavfiV3,
		"-i", deinterlaceSmokeSource,
		"-vf", fmt.Sprintf("setfield=tff,format=%s,hwupload,%s,scale_vaapi=format=nv12,hwdownload,format=nv12", pixFmt, vaapiDeinterlaceFilter),
		ffmpegVideoFramesArg, "3",
		"-an",
		"-f", ffmpegNullMuxer,
		"-",
	)
}

// appendSDRDeinterlaceFilter inserts the appropriate deinterlace filter into
// the SDR graph appended at args[start:].
func appendSDRDeinterlaceFilter(args []string, start int, opts TranscodeOpts) []string {
	// Progressive 8-bit SDR VideoToolbox with silo_subtitles_vt keeps frames as
	// hardware IOSurfaces (never interlaced, verified by vtGPUTextSubtitleEligible),
	// so CPU bwdif must not be prepended.
	if opts.HWAccel == transcodeHWVideoToolbox && vtGPUTextSubtitleActive(opts) {
		return args
	}

	// CPU-decoded frames — and SDR VideoToolbox, which lands decoded frames in
	// system memory without -hwaccel_output_format — deinterlace directly on
	// CPU before any scaling, subtitle rendering, or upload.
	if opts.SoftwareVideoDecode || !isHardwareTranscodeBackend(opts.HWAccel) || opts.HWAccel == transcodeHWVideoToolbox {
		return prependDeinterlaceFilter(args, start, cpuDeinterlaceFilter)
	}

	// NVENC subtitle burn-in that composites on CPU (text without
	// silo_subtitles_cuda, and bitmap without overlay_cuda) already downloads
	// every decoded frame via hwSurfaceToCPUFilter. Deinterlacing right after
	// that download avoids FFmpeg's bwdif_cuda/yadif_cuda -> hwdownload frames
	// context mismatch on progressive frames (under deint=interlaced, CUDA
	// deinterlacers pass progressive frames through in the decoder's
	// hw_frames_ctx, which hwdownload rejects with EINVAL) without adding any
	// CPU roundtrip. The GPU-composited graphs never download: their scale_cuda
	// format conversion follows the CUDA deinterlacer, as on the GPU-only scale
	// graphs.
	if opts.HWAccel == transcodeHWNVENC && opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0 && !nvencGPUOverlayActive(opts) && !nvencGPUTextSubtitleActive(opts) {
		return insertDeinterlaceAfterHWDownload(args, start, opts, cpuDeinterlaceFilter)
	}

	if filter := effectiveHardwareDeinterlaceFilter(opts); filter != "" {
		return prependDeinterlaceFilter(args, start, filter)
	}

	// When a VAAPI/QSV host lacks deinterlace_vaapi, text subtitle burn-in
	// already downloads decoded frames to CPU for libass, so deinterlacing
	// there costs no extra roundtrip. GPU-only graphs (scale and overlay_vaapi)
	// stay on the GPU rather than forcing a full-frame roundtrip.
	if (opts.HWAccel == transcodeHWVAAPI || opts.HWAccel == transcodeHWQSV) &&
		opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0 && !bitmapBurnInActive(opts) {
		return insertDeinterlaceAfterHWDownload(args, start, opts, cpuDeinterlaceFilter)
	}
	return args
}

// prependDeinterlaceFilter makes filter the first stage the decoded video
// reaches in the graph appended at args[start:], or adds a -vf graph holding
// only that filter when none was appended.
func prependDeinterlaceFilter(args []string, start int, filter string) []string {
	for i := start; i+1 < len(args); i++ {
		switch args[i] {
		case videoFilterOption:
			args[i+1] = filter + "," + args[i+1]
			return args
		case videoFilterComplexOption:
			const video = "[0:v:0]"
			args[i+1] = strings.Replace(args[i+1], video, video+filter+"[vdeint];[vdeint]", 1)
			return args
		}
	}
	return append(args, videoFilterOption, filter)
}

// insertDeinterlaceAfterHWDownload places filter immediately after the
// hwSurfaceToCPUFilter prefix of a graph that downloads hardware-decoded frames
// to CPU memory, ensuring frames are deinterlaced before CPU scaling or
// subtitle composition.
func insertDeinterlaceAfterHWDownload(args []string, start int, opts TranscodeOpts, filter string) []string {
	download := hwSurfaceToCPUFilter(opts)
	for i := start; i+1 < len(args); i++ {
		if args[i] == videoFilterOption || args[i] == videoFilterComplexOption {
			args[i+1] = strings.Replace(args[i+1], download, download+","+filter, 1)
			return args
		}
	}
	return args
}
