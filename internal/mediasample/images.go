package mediasample

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// ImageOutput asks for the sampled frame as a JPEG image, encoded by ffmpeg's
// MJPEG encoder at its default quality, in full-range BT.601 4:2:0.
type ImageOutput struct {
	// Width caps the image's display width to at most this many pixels,
	// keeping the aspect ratio and leaving narrower sources at their own
	// width. Zero keeps the source's display size (see pixelAspectFilter);
	// otherwise it must be even.
	Width int `json:"width,omitempty"`
	// ToneMap converts an HDR source to SDR. Nil keeps the decoded colors.
	ToneMap *ToneMap `json:"tone_map,omitempty"`
}

// ToneMap configures HDR-to-SDR conversion of images and sheets. When Source
// is set, Images use the verified GPU tone mapper for the backend when the
// binary provides it (OpenCL on Intel QSV/VAAPI, tonemap_cuda on NVENC,
// scale_vt on VideoToolbox for standard signals) and otherwise decode and
// scale on the GPU before converting in software with tonemap's source-aware
// chain. Software tone mapping needs AllowSoftware.
type ToneMap struct {
	// AllowSoftware lets an attempt tone map HDR luminance in software.
	// Without it, an attempt that cannot convert on hardware fails as
	// unsupported before ffmpeg starts.
	AllowSoftware bool `json:"allow_software,omitempty"`
	// Source is the base signal tonemap.ResolveSource classified the input's
	// video as. With it, Images and Sheets convert according to the source's
	// actual transfer, primaries, range, and Dolby Vision RPU rather than
	// assuming PQ. Empty, for sources whose catalog facts cannot classify
	// them (or a request from an older core), keeps the best-effort software
	// chains on software attempts; an Images hardware attempt assumes PQ.
	Source tonemap.SourceKind `json:"source,omitempty"`
	// Profile81RPU says a PQ Source also carries a Dolby Vision Profile 8.1 RPU,
	// which the filters tonemap.GraphSource names apply. A node that predates the
	// field ignores it and converts the base layer.
	Profile81RPU bool `json:"profile_81_rpu,omitempty"`
}

// ErrToneMapUnsupported marks a pre-exec refusal caused by HDR tone-mapping
// policy or missing filters (rather than a missing hardware render device).
var ErrToneMapUnsupported = errors.New("HDR tone mapping is unsupported")

func (t ToneMap) validate() error {
	if t.Source != "" && !tonemap.ValidSourceKind(t.Source) {
		return fmt.Errorf("tone-map source %q is not a known base signal", t.Source)
	}
	return nil
}

// Image is one decoded image.
type Image struct {
	// Seconds is the media time the frame was asked for.
	Seconds float64 `json:"seconds"`
	JPEG    []byte  `json:"jpeg"`
}

// Best-effort VAAPI tone-map chain used only for unclassified Sheets; Images
// never use procamp_vaapi or tonemap_vaapi. Unclassified software chains live
// in tonemap.UnclassifiedSoftwareConversionFilter.
const (
	vaapiToneMap         = "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc,procamp_vaapi=b=16:c=1,tonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709"
	hwDownloadP010Filter = "hwdownload,format=p010le"
	imageFullRange       = sheetFullRange
	imagePixelFormat     = "yuvj420p"
)

const maxImageWidth = 7680

// pixelAspectFilter scales an image to its display width, applying the
// stream's sample aspect ratio so a frame from non-square-pixel video is not
// squeezed. ffmpeg's sar is 1 when the stream has none, so a square-pixel or
// unknown-SAR source scales to its own size and ffmpeg passes the frame
// through unchanged. round, because ffmpeg truncates the expression and
// floating point lands some exact widths one short. The width is not rounded
// to even, which would shrink an odd-width square source by a pixel, and no
// setsar follows, which would make ffmpeg write a JFIF header for sources
// without a SAR. A ratio outside 1:4 to 4:1 is taken for bad metadata and
// ignored, so such a frame keeps its coded size: applied, it would ask for a
// frame wider than MJPEG allows or a few pixels wide. The escaped commas keep
// the filtergraph parser from splitting the expression.
const pixelAspectFilter = `scale=if(between(sar\,0.25\,4)\,round(iw*sar)\,iw):ih`

func (o ImageOutput) validate() error {
	if o.Width != 0 && (o.Width < 2 || o.Width > maxImageWidth || o.Width%2 != 0) {
		return fmt.Errorf("image width %d must be 0 or even and between 2 and %d", o.Width, maxImageWidth)
	}
	if o.ToneMap != nil {
		return o.ToneMap.validate()
	}
	return nil
}

// softwareToneMaps reports whether a legacy Sheets attempt tone maps in
// software on the accelerator accel.
func (r Request) softwareToneMaps(attempt Attempt, accel string) bool {
	return r.imageToneMap() != nil && (!attempt.Hardware || framesInSystemMemory(accel))
}

// imageToneMap is the tone mapping an Images or Sheets output asks for.
func (r Request) imageToneMap() *ToneMap {
	switch {
	case r.Images != nil:
		return r.Images.ToneMap
	case r.Sheets != nil:
		return r.Sheets.ToneMap
	}
	return nil
}

// toneMapResolver caches the binary's capability inventory and resolved
// software tone-map chain at most once per run, so a hardware attempt that
// falls back to software does not reload capabilities and a failed load is not
// retried by the next attempt.
type toneMapResolver struct {
	capsDone    bool
	caps        Capabilities
	capsFailure *AttemptError

	done    bool
	filter  string
	failure *AttemptError
}

func (t *toneMapResolver) loadCaps(ctx context.Context, r Runner) (Capabilities, *AttemptError) {
	if !t.capsDone {
		load := r.Capabilities
		if load == nil {
			load = LoadCapabilities
		}
		caps, err := load(ctx, r.FFmpegPath)
		if err != nil {
			t.capsFailure = &AttemptError{Reason: ReasonCapabilities, Err: err}
		} else {
			t.caps = caps
		}
		t.capsDone = true
	}
	if t.capsFailure != nil {
		failure := *t.capsFailure
		return Capabilities{}, &failure
	}
	return t.caps, nil
}

// source returns the software chain that converts the base signal kind for
// Sheets (including HDR side-data removal), chosen once per run.
func (t *toneMapResolver) source(ctx context.Context, r Runner, kind tonemap.SourceKind, profile81RPU bool) (string, *AttemptError) {
	if !t.done {
		caps, failure := t.loadCaps(ctx, r)
		if failure != nil {
			t.failure = failure
		} else {
			t.filter, t.failure = selectSourceToneMap(caps, kind, profile81RPU)
		}
		t.done = true
	}
	if t.failure != nil {
		failure := *t.failure
		return "", &failure
	}
	return t.filter, nil
}

func (t *toneMapResolver) resolve(ctx context.Context, r Runner) (string, *AttemptError) {
	if !t.done {
		caps, failure := t.loadCaps(ctx, r)
		if failure != nil {
			t.failure = failure
		} else {
			t.filter, t.failure = selectSoftwareToneMap(caps)
		}
		t.done = true
	}
	if t.failure != nil {
		failure := *t.failure
		return "", &failure
	}
	return t.filter, nil
}

// selectSoftwareToneMap picks the best-effort software tone-map chain the
// binary offers: Silo FFmpeg's silo_tonemap, then Jellyfin's tonemapx
// (BT.2390), else the standard tonemap filter's Hable curve (which requires
// zscale).
func selectSoftwareToneMap(caps Capabilities) (string, *AttemptError) {
	switch {
	case caps.siloSoftwareToneMap:
		return tonemap.UnclassifiedSoftwareConversionFilter(tonemap.SoftwareFilterSilo), nil
	case caps.softwareBT2390:
		return tonemap.UnclassifiedSoftwareConversionFilter(tonemap.SoftwareFilterBT2390), nil
	case !caps.HasFilter("zscale"):
		return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg lacks the required zscale filter", ErrToneMapUnsupported)}
	case caps.HasFilter(tonemap.SoftwareFilterHable):
		return tonemap.UnclassifiedSoftwareConversionFilter(tonemap.SoftwareFilterHable), nil
	}
	return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg lacks the required silo_tonemap, tonemapx, or tonemap filter", ErrToneMapUnsupported)}
}

// selectSourceToneMap picks the chain playback converts the base signal kind
// with in software (tonemap.SoftwareFilter), on a filter the binary lists:
// Silo FFmpeg's silo_tonemap, then Jellyfin's tonemapx (both apply Dolby
// Vision RPUs), else the standard tonemap filter's Hable curve for standard
// signals. Every chain needs sidedata.
func selectSourceToneMap(caps Capabilities, kind tonemap.SourceKind, profile81RPU bool) (string, *AttemptError) {
	if !caps.HasFilter("sidedata") {
		return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg lacks the required sidedata filter", ErrToneMapUnsupported)}
	}
	switch {
	case caps.siloSoftwareToneMap:
		return tonemap.SoftwareFilter(tonemap.GraphSource(kind, tonemap.SoftwareFilterSilo, profile81RPU), tonemap.SoftwareFilterSilo), nil
	case tonemap.IsSDRSource(kind):
		if !caps.HasFilter("zscale") {
			return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg lacks the required zscale filter", ErrToneMapUnsupported)}
		}
		return tonemap.SoftwareFilter(kind, ""), nil
	case caps.softwareBT2390:
		return tonemap.SoftwareFilter(kind, tonemap.SoftwareFilterBT2390), nil
	case !caps.HasFilter("zscale"):
		return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg lacks the required zscale filter", ErrToneMapUnsupported)}
	case kind != tonemap.SourceDolbyVision && caps.HasFilter(tonemap.SoftwareFilterHable):
		return tonemap.SoftwareFilter(kind, tonemap.SoftwareFilterHable), nil
	}
	return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg has no tone-map filter that converts a %s source", ErrToneMapUnsupported, kind)}
}

// selectImageSourceToneMap picks the software conversion chain for an Images
// output without HDR side-data deletion (MJPEG writes no HDR side data, and
// stock FFmpeg 6.1 lacks DOVI_RPU_BUFFER in sidedata).
func selectImageSourceToneMap(caps Capabilities, kind tonemap.SourceKind, profile81RPU bool) (string, *AttemptError) {
	switch {
	case caps.siloSoftwareToneMap:
		return tonemap.SoftwareConversionFilter(tonemap.GraphSource(kind, tonemap.SoftwareFilterSilo, profile81RPU), tonemap.SoftwareFilterSilo), nil
	case tonemap.IsSDRSource(kind):
		if !caps.HasFilter("zscale") {
			return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg lacks the required zscale filter", ErrToneMapUnsupported)}
		}
		return tonemap.SoftwareConversionFilter(kind, ""), nil
	case caps.softwareBT2390:
		return tonemap.SoftwareConversionFilter(kind, tonemap.SoftwareFilterBT2390), nil
	case !caps.HasFilter("zscale"):
		return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg lacks the required zscale filter", ErrToneMapUnsupported)}
	case kind != tonemap.SourceDolbyVision && caps.HasFilter(tonemap.SoftwareFilterHable):
		return tonemap.SoftwareConversionFilter(kind, tonemap.SoftwareFilterHable), nil
	}
	return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: configured FFmpeg has no tone-map filter that converts a %s source", ErrToneMapUnsupported, kind)}
}

// softwareToneMapFilter settles, before ffmpeg starts, the legacy software
// tone-map chain a Sheets attempt needs, or "" when it needs none.
func (r Runner) softwareToneMapFilter(ctx context.Context, req Request, attempt Attempt, toneMap *toneMapResolver) (string, *AttemptError) {
	if !req.softwareToneMaps(attempt, r.HWAccel) {
		return "", nil
	}
	if !req.imageToneMap().AllowSoftware {
		return "", &AttemptError{Reason: ReasonUnsupported, Err: fmt.Errorf("%w: software HDR tone mapping is disabled", ErrToneMapUnsupported)}
	}
	return toneMap.resolve(ctx, r)
}

type imageToneMapMode int

const (
	imageToneMapNone imageToneMapMode = iota
	imageToneMapSoftware
	imageToneMapOpenCL
	imageToneMapCUDA
	imageToneMapVideoToolbox
)

type imageToneMapPlan struct {
	mode     imageToneMapMode
	kind     tonemap.SourceKind
	filter   string
	software string
}

func (r Runner) isIntelVAAPI(device string) bool {
	if r.IsIntelVAAPI != nil {
		return r.IsIntelVAAPI(device)
	}
	return tonemap.IsIntelDRMDevice(device)
}

func softwareToneMapDisabledError() *AttemptError {
	return &AttemptError{
		Reason: ReasonUnsupported,
		Err:    fmt.Errorf("%w: software HDR tone mapping is disabled", ErrToneMapUnsupported),
	}
}

// resolveImageToneMap settles how an image attempt converts HDR before ffmpeg
// starts. Classified sources use verified GPU tone mapping where the backend
// and FFmpeg binary support it (OpenCL on Intel QSV/VAAPI, tonemap_cuda on
// NVENC, scale_vt on VideoToolbox for standard signals). When a GPU tone
// mapper is unavailable or unsafe for the signal (for example stock FFmpeg
// without tonemap_cuda, AMD VAAPI, full-range PQ, or Dolby Vision Profile 5 on
// VideoToolbox), hardware attempts still decode and scale on the GPU and
// convert in software if AllowSoftware is set.
func (r Runner) resolveImageToneMap(ctx context.Context, req Request, attempt Attempt, hw hardwareDecode, toneMap *toneMapResolver) (imageToneMapPlan, *AttemptError) {
	tm := req.Images.ToneMap
	if tm == nil {
		return imageToneMapPlan{mode: imageToneMapNone}, nil
	}
	kind := tm.Source
	if !attempt.Hardware {
		return r.resolveSoftwareImageToneMap(ctx, tm, kind, toneMap)
	}
	if kind == "" {
		// Legacy callers (such as an older core sending tone_map=true without
		// tone_map_source during a node-first rolling upgrade) default to
		// HDR10 so hardware-only nodes keep using GPU tone mapping.
		kind = tonemap.SourcePQ
	}
	if !tm.AllowSoftware && !tonemap.IsSDRSource(kind) && r.hardwareCannotToneMap(hw) {
		return imageToneMapPlan{}, softwareToneMapDisabledError()
	}
	caps, failure := toneMap.loadCaps(ctx, r)
	if failure != nil {
		return imageToneMapPlan{}, failure
	}
	if plan, ok := r.selectHardwareImageToneMap(caps, hw, kind, req.Images.Width); ok {
		plan.kind = tonemap.GraphSource(kind, plan.filter, tm.Profile81RPU)
		return plan, nil
	}
	if tonemap.IsSDRSource(kind) {
		// SDR base layers only need gamut conversion (no luminance tone
		// mapping); scale_vaapi leaves BT.2020 primaries unconverted on Intel,
		// so all non-VideoToolbox backends normalize via zscale after download.
		return resolveImageSourcePlan(caps, kind, tm.Profile81RPU)
	}
	if !tm.AllowSoftware {
		return imageToneMapPlan{}, softwareToneMapDisabledError()
	}
	return resolveImageSourcePlan(caps, kind, tm.Profile81RPU)
}

func (r Runner) resolveSoftwareImageToneMap(ctx context.Context, tm *ToneMap, kind tonemap.SourceKind, toneMap *toneMapResolver) (imageToneMapPlan, *AttemptError) {
	if !tm.AllowSoftware && !tonemap.IsSDRSource(kind) {
		return imageToneMapPlan{}, softwareToneMapDisabledError()
	}
	if kind == "" {
		sw, failure := toneMap.resolve(ctx, r)
		if failure != nil {
			return imageToneMapPlan{}, failure
		}
		return imageToneMapPlan{mode: imageToneMapSoftware, software: sw}, nil
	}
	caps, failure := toneMap.loadCaps(ctx, r)
	if failure != nil {
		return imageToneMapPlan{}, failure
	}
	return resolveImageSourcePlan(caps, kind, tm.Profile81RPU)
}

func resolveImageSourcePlan(caps Capabilities, kind tonemap.SourceKind, profile81RPU bool) (imageToneMapPlan, *AttemptError) {
	sw, failure := selectImageSourceToneMap(caps, kind, profile81RPU)
	if failure != nil {
		return imageToneMapPlan{}, failure
	}
	return imageToneMapPlan{mode: imageToneMapSoftware, kind: kind, software: sw}, nil
}

// hardwareCannotToneMap reports whether hw has no verified GPU tone mapper
// regardless of FFmpeg's filter listing, so a hardware-only attempt can be
// refused before loading capabilities.
func (r Runner) hardwareCannotToneMap(hw hardwareDecode) bool {
	return hw.Accel == hwAccelVAAPI && !r.isIntelVAAPI(hw.Device)
}

// selectHardwareImageToneMap picks a verified GPU tone-mapping mode when hw and
// caps support kind directly. Silo FFmpeg's GPU filters (silo_tonemap_opencl,
// silo_tonemap_cuda, silo_tonemap_vt) are preferred over Jellyfin/stock filters
// and additionally support full-range PQ and VideoToolbox Dolby Vision.
func (r Runner) selectHardwareImageToneMap(caps Capabilities, hw hardwareDecode, kind tonemap.SourceKind, width int) (imageToneMapPlan, bool) {
	if tonemap.IsSDRSource(kind) {
		switch hw.Accel {
		case hwAccelVideoToolbox:
			if caps.siloVTToneMap && caps.HasFilter("hwdownload") {
				return imageToneMapPlan{mode: imageToneMapVideoToolbox, kind: kind, filter: tonemap.HardwareFilterSiloVideoToolbox}, true
			}
			if caps.HasFilter(tonemap.HardwareFilterVideoToolbox) && caps.HasFilter("hwdownload") {
				return imageToneMapPlan{mode: imageToneMapVideoToolbox, kind: kind, filter: tonemap.HardwareFilterVideoToolbox}, true
			}
		case hwAccelNVENC:
			if caps.siloCUDAToneMap && caps.HasFilter("hwdownload") && (width <= 0 || caps.HasFilter("scale_cuda")) {
				return imageToneMapPlan{mode: imageToneMapCUDA, kind: kind, filter: tonemap.HardwareFilterSiloCUDA}, true
			}
		}
		return imageToneMapPlan{}, false
	}
	switch {
	case hw.Accel == hwAccelQSV || (hw.Accel == hwAccelVAAPI && r.isIntelVAAPI(hw.Device)):
		if caps.HasFilter("hwmap") && caps.HasFilter("scale_vaapi") && caps.HasFilter("hwdownload") {
			if caps.siloOpenCLToneMap {
				return imageToneMapPlan{mode: imageToneMapOpenCL, kind: kind, filter: tonemap.HardwareFilterSiloOpenCL}, true
			}
			if kind != tonemap.SourcePQFullRange && caps.openCLToneMap {
				return imageToneMapPlan{mode: imageToneMapOpenCL, kind: kind, filter: tonemap.HardwareFilterOpenCL}, true
			}
		}
	case hw.Accel == hwAccelNVENC:
		if caps.HasFilter("hwdownload") && (width <= 0 || caps.HasFilter("scale_cuda")) {
			if caps.siloCUDAToneMap {
				return imageToneMapPlan{mode: imageToneMapCUDA, kind: kind, filter: tonemap.HardwareFilterSiloCUDA}, true
			}
			if kind != tonemap.SourcePQFullRange && caps.cudaToneMap {
				return imageToneMapPlan{mode: imageToneMapCUDA, kind: kind, filter: tonemap.HardwareFilterCUDA}, true
			}
		}
	case hw.Accel == hwAccelVideoToolbox:
		if caps.HasFilter("hwdownload") {
			if caps.siloVTToneMap {
				return imageToneMapPlan{mode: imageToneMapVideoToolbox, kind: kind, filter: tonemap.HardwareFilterSiloVideoToolbox}, true
			}
			if kind != tonemap.SourceDolbyVision && kind != tonemap.SourcePQFullRange && caps.HasFilter(tonemap.HardwareFilterVideoToolbox) {
				return imageToneMapPlan{mode: imageToneMapVideoToolbox, kind: kind, filter: tonemap.HardwareFilterVideoToolbox}, true
			}
		}
	}
	return imageToneMapPlan{}, false
}

// prepareImage settles what an image attempt on hw needs before ffmpeg
// starts: its tone-map plan, and the arguments.
func (r Runner) prepareImage(ctx context.Context, req Request, attempt Attempt, hw hardwareDecode, toneMap *toneMapResolver) ([]string, *AttemptError) {
	plan, failure := r.resolveImageToneMap(ctx, req, attempt, hw, toneMap)
	if failure != nil {
		return nil, failure
	}
	args, err := buildImageArgs(req, attempt, hw, plan)
	if err != nil {
		return nil, &AttemptError{Reason: ReasonArgs, Err: err}
	}
	return args, nil
}

// gpuImageScale scales GPU surfaces of accel down to gpuScaleFactor times the
// requested display width (or keeps their size when width is 0) into format,
// ready for hwdownload or OpenCL mapping.
func gpuImageScale(accel, format string, width int) string {
	size := ""
	if width > 0 {
		size = fmt.Sprintf("w=min(iw\\,%d):h=-2:", gpuScaleFactor*width)
	}
	if accel == hwAccelNVENC {
		if width > 0 {
			return "scale_cuda=" + size + "interp_algo=bilinear:format=" + format
		}
		return "scale_cuda=format=" + format
	}
	return "scale_vaapi=" + size + "format=" + format
}

// imageWidthScale caps a software frame's width to at most width (even,
// keeping the aspect ratio and leaving narrower sources un-upscaled).
func imageWidthScale(width int, fullRange bool) string {
	scale := fmt.Sprintf("scale=trunc(min(iw\\,%d)/2)*2:-2:flags=area", width)
	if fullRange {
		return scale + ":" + imageFullRange
	}
	return scale
}

// appendImageSDRTail appends display-aspect scaling, optional width downscale,
// and full-range BT.601 conversion for JFIF JPEG output.
func appendImageSDRTail(filters []string, width int) []string {
	if width > 0 {
		return append(filters, pixelAspectFilter, imageWidthScale(width, true), "format="+imagePixelFormat)
	}
	return append(filters, pixelAspectFilter+":"+imageFullRange, "format="+imagePixelFormat)
}

// buildImageArgs builds the arguments of an At request with an Images
// output: log level error, hardware decode options, an accurate input seek,
// color/scale filtering, and one MJPEG frame on stdout in full-range BT.601.
func buildImageArgs(req Request, attempt Attempt, hw hardwareDecode, plan imageToneMapPlan) ([]string, error) {
	if req.At == nil || req.Images == nil {
		return nil, errors.New("images need a single-frame sampling mode")
	}
	if req.Images.ToneMap != nil && plan.mode == imageToneMapNone {
		return nil, errors.New("HDR image extraction requires a tone-map plan")
	}
	args := []string{hideBanner, logLevelOption, errorLogLevel, "-max_pixels", strconv.Itoa(decodeMaxPixels)}
	if req.Threads > 0 {
		args = append(args, "-filter_threads", strconv.Itoa(req.Threads))
	}
	if attempt.Hardware {
		if !SupportsHardwareImages(hw.Accel) {
			return nil, fmt.Errorf("hardware decode does not support %q", hw.Accel)
		}
		vtSurfaces := plan.mode == imageToneMapVideoToolbox
		openCL := plan.mode == imageToneMapOpenCL
		decode, err := hardwareDecodeArgsWithOpenCL(hw, vtSurfaces, openCL)
		if err != nil {
			return nil, err
		}
		args = append(args, decode...)
	}

	width := req.Images.Width
	var filters []string
	switch plan.mode {
	case imageToneMapNone:
		if attempt.Hardware && !framesInSystemMemory(hw.Accel) {
			filters = append(filters, gpuImageScale(hw.Accel, "nv12", width), hwDownloadFilter)
		}
		filters = appendImageSDRTail(filters, width)
	case imageToneMapOpenCL:
		filters = append(filters,
			tonemap.SourceParameters(plan.kind),
			gpuImageScale(hw.Accel, "p010", width),
			"hwmap=derive_device=opencl:mode=read",
			tonemap.OpenCLToneMapFilter(plan.filter, plan.kind),
			hwDownloadFilter,
		)
		filters = appendImageSDRTail(filters, width)
	case imageToneMapCUDA:
		filters = append(filters, tonemap.SourceParameters(plan.kind), tonemap.CUDAFilterWith(plan.filter, plan.kind, 0))
		if width > 0 {
			filters = append(filters, gpuImageScale(hwAccelNVENC, "nv12", width))
		}
		filters = append(filters, hwDownloadFilter)
		filters = appendImageSDRTail(filters, width)
	case imageToneMapVideoToolbox:
		if tonemap.VideoToolboxOutputsHardwareNV12(plan.filter) {
			filters = append(filters,
				tonemap.SourceParameters(plan.kind),
				tonemap.VideoToolboxToneMapFilter(plan.filter, plan.kind, 0),
				hwDownloadFilter,
			)
		} else {
			filters = append(filters,
				tonemap.SourceParameters(plan.kind),
				tonemap.VideoToolboxFilter("iw", "ih"),
				tonemap.VideoToolboxDownloadFilter(req.VideoBitDepth),
			)
		}
		filters = appendImageSDRTail(filters, width)
	case imageToneMapSoftware:
		if plan.software == "" {
			return nil, errors.New("HDR image extraction requires a software tone-map filter")
		}
		if attempt.Hardware && !framesInSystemMemory(hw.Accel) {
			filters = append(filters, gpuImageScale(hw.Accel, "p010", width), hwDownloadP010Filter)
		}
		if width > 0 {
			filters = append(filters, pixelAspectFilter, imageWidthScale(width, false), plan.software, "scale="+imageFullRange, "format="+imagePixelFormat)
		} else {
			filters = append(filters, plan.software, pixelAspectFilter+":"+imageFullRange, "format="+imagePixelFormat)
		}
	default:
		return nil, fmt.Errorf("unknown image tone-map mode %d", plan.mode)
	}

	args = append(args,
		"-ss", fmt.Sprintf("%.3f", req.At.Seconds),
		"-i", req.Input,
		videoFilterOption, strings.Join(filters, ","),
	)
	// Threads bounds the filter graph and the encoder, never the decoder: an
	// accurate seek decodes every frame from the previous keyframe, and with
	// a capped decoder that runs several times past the extraction budgets.
	// libavcodec already limits its automatic decoder threads to 16. After
	// -i, -threads is an output option.
	if req.Threads > 0 {
		args = append(args, "-threads", strconv.Itoa(req.Threads))
	}
	return append(args,
		"-frames:v", "1",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"-",
	), nil
}

// Bounds on one extracted frame, so a crafted file cannot make ffmpeg or the
// caller hold an unbounded frame in memory.
const (
	// MaxImagePixels is the largest frame, in pixels, an image attempt
	// decodes. It equals imageutil's source budget (maxSourcePixels), which
	// every consumer of an extracted frame already enforces, so a frame at
	// its decoded size or wider that yields a result is not refused. The
	// limit is on the decoded size, which decides the decoder's memory: a
	// larger source that pixelAspectFilter would narrow to under the budget
	// is refused.
	MaxImagePixels = 100_000_000
	// decodeMaxPixels is the -max_pixels ffmpeg gets. ffmpeg compares the
	// width rounded up to its stride alignment, up to 64 on x86, so a frame
	// just under MaxImagePixels would be refused at that value. A sixteenth
	// of headroom covers the rounding for any frame at least 1024 wide.
	decodeMaxPixels = MaxImagePixels + MaxImagePixels/16
	// MaxImageBytes is the most one encoded frame may be. The worst case at
	// MaxImagePixels, noise at ffmpeg's default MJPEG quality, is about 25 MB.
	MaxImageBytes = 64 << 20
)

// ErrImageTooLarge means ffmpeg wrote an image over MaxImageBytes.
var ErrImageTooLarge = errors.New("image too large")

// image runs an image attempt. The output is a single MJPEG frame, so
// ffmpeg's whole stdout is the image, up to MaxImageBytes.
func (a attemptRun) image(req Request, args []string) (Result, *AttemptError) {
	stdout := &cappedBuffer{limit: MaxImageBytes}
	// At -loglevel error a read or decode failure can accompany a zero
	// exit, or be hidden by the final "received no packets" summary.
	// Neither is a clean seek past the end of the video.
	var diagnostics stderrRouter
	failure := a.exec(req, args, nil, stdout, func(line string) {
		if !strings.Contains(line, "received no packets") {
			diagnostics.keep(line)
		}
	})
	// The overflow decides: the refused write closes ffmpeg's stdout, so
	// ffmpeg exits on a broken pipe and exec reports that exit instead.
	if stdout.overflowed {
		return Result{}, &AttemptError{Decoder: a.decoder, Reason: ReasonOutput, Err: fmt.Errorf("%w: ffmpeg wrote more than %d bytes", ErrImageTooLarge, MaxImageBytes)}
	}
	if stdout.buf.Len() == 0 && len(diagnostics.tail) != 0 {
		if failure == nil {
			failure = &AttemptError{Decoder: a.decoder, Reason: ReasonOutput, Err: errors.New("ffmpeg wrote no image")}
		}
		failure.StderrTail = diagnostics.Tail()
	}
	if failure != nil {
		return Result{}, failure
	}
	if stdout.buf.Len() == 0 {
		return Result{}, &AttemptError{Decoder: a.decoder, Reason: ReasonEmpty, Err: errors.New("ffmpeg wrote no image")}
	}
	return Result{Decoder: a.decoder, Images: []Image{{Seconds: req.At.Seconds, JPEG: stdout.buf.Bytes()}}}, nil
}

// cappedBuffer collects up to limit bytes and refuses the write that would
// pass it.
type cappedBuffer struct {
	buf        bytes.Buffer
	limit      int
	overflowed bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.overflowed || b.buf.Len()+len(p) > b.limit {
		b.overflowed = true
		return 0, ErrImageTooLarge
	}
	return b.buf.Write(p)
}
