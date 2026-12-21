package playback

import (
	"context"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

const (
	sdrCapUnset uint8 = 0
	sdrCapNo    uint8 = 1
	sdrCapYes   uint8 = 2
)

const (
	siloScaleFilterName       = "silo_scale"
	siloScaleCUDAFilterName   = "silo_scale_cuda"
	siloScaleOpenCLFilterName = "silo_scale_opencl"
	siloScaleVTFilterName     = "silo_scale_vt"

	nvencH264TFProbeBackend        = "nvenc:sdr_h264_tf"
	nvencHEVCQualityTFProbeBackend = "nvenc:sdr_hevc_quality_tf"
	nvencHEVCSplitEncProbeBackend  = "nvenc:sdr_hevc_split_encode"
)

// sdrCapabilityState snapshots probed SDR filter and encoder capabilities once
// per start so command builders stay pure and deterministic within a single
// FFmpeg invocation. Derived at runtime, never frozen into recipe cards or
// stream tokens.
type sdrCapabilityState struct {
	siloScale          uint8
	siloScaleCUDA      uint8
	qsvSubtitleScale   uint8
	qsvOneThread       bool
	siloScaleVT        uint8
	vtVBR              uint8
	qsvVME             uint8
	amdVAAPI           uint8
	intelLowPower      uint8
	qsvNativeDec       uint8
	qsvVPP             uint8
	qsvVPPVE           uint8
	qsvDecodeAhead     uint8
	nvencH264TF        uint8
	nvencHEVCQualityTF uint8
	nvencHEVCSplitEnc  uint8
}

type sdrFilterCacheEntry struct {
	output    []byte
	definite  bool
	expiresAt time.Time
}

type sdrBoolCacheEntry struct {
	value     bool
	definite  bool
	expiresAt time.Time
}

type sdrQSVVPPCacheEntry struct {
	hasVPP    bool
	hasVE     bool
	definite  bool
	expiresAt time.Time
}

var (
	sdrCapCacheMu       sync.Mutex
	sdrFilterListCache  = make(map[string]sdrFilterCacheEntry)
	sdrDecoderListCache = make(map[string]sdrFilterCacheEntry)
	sdrQSVVPPCache      = make(map[string]sdrQSVVPPCacheEntry)
	sdrVTVBRCache       = make(map[string]sdrBoolCacheEntry)
	sdrQSVVMECache      = make(map[string]sdrBoolCacheEntry)
	sdrCapProbeFlight   singleflight.Group

	// Runtime capability probe seams; tests replace these for fake FFmpeg paths
	// or to exercise silo4/5 vs silo6 / iGPU vs dGPU / pre-Blackwell / libmfx
	// fallbacks.
	siloScaleSupported            = supportsSiloScale
	siloScaleCUDASupported        = supportsSiloScaleCUDA
	siloScaleVTSupported          = supportsSiloScaleVT
	vtVBRSupported                = supportsVideoToolboxVBR
	qsvSupportsVME                = probeQSVSupportsVME
	isAMDDRMDevice                = tonemap.IsAMDDRMDevice
	isArcA310                     = tonemap.IsArcA310
	intelLowPowerSupported        = probeIntelLowPower
	qsvNativeDecoderSupported     = supportsQSVNativeDecoder
	qsvVPPCapabilities            = probeQSVVPPCapabilities
	nvencH264TFSupported          = probeNVENCH264TF
	nvencHEVCQualityTFSupported   = probeNVENCHEVCQualityTF
	nvencHEVCSplitEncodeSupported = probeNVENCHEVCSplitEncode
)

// invalidateSDRCapabilityCaches drops cached filter/decoder listings, vpp_qsv
// capability results, VideoToolbox VBR encoder-help results, and QSV VME/VDENC
// verdicts. Called by InvalidateHWProbeCache while holding hwProbeCache.
func invalidateSDRCapabilityCaches() {
	sdrCapCacheMu.Lock()
	sdrFilterListCache = make(map[string]sdrFilterCacheEntry)
	sdrDecoderListCache = make(map[string]sdrFilterCacheEntry)
	sdrQSVVPPCache = make(map[string]sdrQSVVPPCacheEntry)
	sdrVTVBRCache = make(map[string]sdrBoolCacheEntry)
	sdrQSVVMECache = make(map[string]sdrBoolCacheEntry)
	sdrCapCacheMu.Unlock()
}

// publishSDRCacheEntry stores an SDR capability cache entry only when the
// hardware probe generation has not advanced since the probe started. It
// acquires hwProbeCache before sdrCapCacheMu — the exact lock order used by
// InvalidateHWProbeCache — so concurrent invalidations can neither deadlock
// nor slip between the generation check and map write.
func publishSDRCacheEntry(gen uint64, store func()) {
	hwProbeCache.Lock()
	defer hwProbeCache.Unlock()
	if hwProbeCache.generation != gen {
		return
	}
	sdrCapCacheMu.Lock()
	defer sdrCapCacheMu.Unlock()
	store()
}

func sdrCapFlag(supported bool) uint8 {
	if supported {
		return sdrCapYes
	}
	return sdrCapNo
}

func effectiveTargetVideoCodec(opts TranscodeOpts) string {
	codec := strings.ToLower(strings.TrimSpace(opts.TargetCodecVideo))
	if codec == "" {
		return transcodeCodecH264
	}
	return codec
}

// resolveSDRCapabilitiesContext probes the SDR filter and encoder capabilities
// relevant to opts once per start under ctx. A canceled ctx stops waiting and
// returns ctx.Err(); unsupported capabilities simply resolve to sdrCapNo so
// startup falls back cleanly across stock FFmpeg, silo4/silo5, and silo6.
func resolveSDRCapabilitiesContext(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// HDR tone-mapping retains its dedicated encoder/filter recipes untouched,
	// so skip all SDR capability probes when ToneMapMode is active.
	if opts.ToneMapMode != "" {
		return opts, nil
	}
	codec := effectiveTargetVideoCodec(opts)
	if codec == codecCopyV3 {
		return opts, nil
	}
	bin := ResolveFFmpegPath(opts.FFmpegPath)
	effHW := opts.HWAccel
	if opts.softwareEncode {
		effHW = transcodeHWNone
	}
	// Text and bitmap burn-in use their own graphs without the CPU SDR scaler.
	if opts.sdrCaps.siloScale == sdrCapUnset && (!opts.SubtitleBurnIn || opts.SubtitleTrackIndex < 0) &&
		(effHW == transcodeHWNone || opts.SoftwareVideoDecode || opts.HWAccel == transcodeHWVideoToolbox) &&
		sourceNeedsScale(opts) {
		opts.sdrCaps.siloScale = sdrCapFlag(siloScaleSupported(ctx, bin))
		if err := ctx.Err(); err != nil {
			return opts, err
		}
	}
	switch opts.HWAccel {
	case transcodeHWNVENC:
		return resolveNVENCSDRCapabilities(ctx, opts, bin, codec)
	case transcodeHWQSV:
		return resolveQSVSDRCapabilities(ctx, opts, bin, codec)
	case transcodeHWVAAPI:
		if opts.sdrCaps.amdVAAPI == sdrCapUnset && (codec == transcodeCodecH264 || codec == transcodeCodecHEVC) &&
			!opts.preparedFileEncode && !opts.softwareEncode && (opts.TargetBitrateKbps > 0 || bitmapBurnInActive(opts)) {
			device := PickRenderDevice(opts.HWDevice)
			if device == "" {
				device = defaultRenderDevicePath
			}
			opts.sdrCaps.amdVAAPI = sdrCapFlag(isAMDDRMDevice(device))
		}
		if opts.sdrCaps.amdVAAPI == sdrCapYes {
			// Radeon cannot composite with overlay_vaapi. Keep the hardware
			// encoder and use the existing bitmap overlay and upload path.
			if bitmapBurnInActive(opts) {
				opts.SoftwareVideoDecode = true
			}
			opts.sdrCaps.qsvVME = sdrCapNo
			return opts, ctx.Err()
		}
		if opts.sdrCaps.qsvVME == sdrCapUnset {
			opts.sdrCaps.qsvVME = sdrCapFlag(qsvSupportsVME(ctx, bin, opts.HWDevice))
			if err := ctx.Err(); err != nil {
				return opts, err
			}
		}
		if needIntelLowPowerProbe(opts, codec) && opts.sdrCaps.intelLowPower == sdrCapUnset {
			opts.sdrCaps.intelLowPower = sdrCapFlag(intelLowPowerForMode(ctx, bin, opts, codec))
		}
		return opts, ctx.Err()
	case transcodeHWVideoToolbox:
		return resolveVideoToolboxSDRCapabilities(ctx, opts, bin)
	default:
		return opts, nil
	}
}

func needIntelLowPowerProbe(opts TranscodeOpts, codec string) bool {
	if opts.preparedFileEncode || opts.softwareEncode {
		return false
	}
	if codec == transcodeCodecHEVC {
		return opts.HWAccel == transcodeHWQSV ||
			(NormalizeTranscodePreset(opts.TranscodePreset) == TranscodePresetSpeed && qsvVMEActive(opts))
	}
	return codec == transcodeCodecH264 &&
		NormalizeTranscodePreset(opts.TranscodePreset) == TranscodePresetSpeed &&
		qsvVMEActive(opts)
}

func resolveQSVSDRCapabilities(ctx context.Context, opts TranscodeOpts, bin, codec string) (TranscodeOpts, error) {
	if opts.sdrCaps.qsvSubtitleScale == sdrCapUnset {
		opts.sdrCaps.qsvSubtitleScale, opts.sdrCaps.qsvOneThread = qsvSubtitleScaleCapability(ctx, bin, opts)
		if err := ctx.Err(); err != nil {
			return opts, err
		}
	}
	if opts.sdrCaps.qsvVME == sdrCapUnset {
		opts.sdrCaps.qsvVME = sdrCapFlag(qsvSupportsVME(ctx, bin, opts.HWDevice))
		if err := ctx.Err(); err != nil {
			return opts, err
		}
	}
	if needIntelLowPowerProbe(opts, codec) && opts.sdrCaps.intelLowPower == sdrCapUnset {
		opts.sdrCaps.intelLowPower = sdrCapFlag(intelLowPowerForMode(ctx, bin, opts, codec))
		if err := ctx.Err(); err != nil {
			return opts, err
		}
	}
	if opts.SoftwareVideoDecode || !opts.SourceVideoProgressive ||
		(opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0) ||
		!isAVCOrHEVCSource(opts.SourceVideoCodec) {
		return opts, ctx.Err()
	}
	if opts.sdrCaps.qsvNativeDec == sdrCapUnset {
		opts.sdrCaps.qsvNativeDec = sdrCapFlag(qsvNativeDecoderSupported(ctx, bin, qsvNativeInputDecoder(opts.SourceVideoCodec)))
		if err := ctx.Err(); err != nil {
			return opts, err
		}
	}
	if opts.sdrCaps.qsvVPP == sdrCapUnset || opts.sdrCaps.qsvVPPVE == sdrCapUnset {
		hasVPP, hasVE := qsvVPPCapabilities(ctx, bin)
		opts.sdrCaps.qsvVPP = sdrCapFlag(hasVPP)
		opts.sdrCaps.qsvVPPVE = sdrCapFlag(hasVE)
	}
	if opts.sdrCaps.qsvDecodeAhead == sdrCapUnset {
		opts.sdrCaps.qsvDecodeAhead = sdrCapFlag(qsvDecodeAhead(opts, codec))
	}
	return opts, ctx.Err()
}

// On AVC downscales, buffering more decoded frames keeps the fixed function
// encoder fed. Leave the queue short on a shared GPU to avoid delaying other
// streams' first segments. The allocator already counts this start.
func qsvDecodeAhead(opts TranscodeOpts, codec string) bool {
	if opts.preparedFileEncode || NormalizeTranscodePreset(opts.TranscodePreset) != TranscodePresetBalanced ||
		!sourceIsKnown8Bit(opts) || qsvNativeInputDecoder(opts.SourceVideoCodec) != encoderH264QSV ||
		opts.sdrCaps.qsvVPPVE != sdrCapYes || opts.HWDevice == "" {
		return false
	}
	if opts.sdrCaps.qsvVME == sdrCapYes && (codec != transcodeCodecHEVC || opts.sdrCaps.intelLowPower != sdrCapYes) {
		return false
	}
	height, ok := scaleTargetHeight(opts.TargetResolution)
	return ok && opts.SourceVideoHeight > height && hwDeviceActiveCount(opts.HWDevice) <= 1
}

func resolveNVENCSDRCapabilities(ctx context.Context, opts TranscodeOpts, bin, codec string) (TranscodeOpts, error) {
	if opts.softwareEncode {
		return opts, nil
	}
	if opts.ToneMapMode == "" && opts.sdrCaps.siloScaleCUDA == sdrCapUnset {
		opts.sdrCaps.siloScaleCUDA = sdrCapFlag(siloScaleCUDASupported(ctx, bin))
		if err := ctx.Err(); err != nil {
			return opts, err
		}
	}
	if opts.preparedFileEncode {
		return opts, nil
	}
	preset := NormalizeTranscodePreset(opts.TranscodePreset)
	switch {
	case codec == transcodeCodecH264 && preset == TranscodePresetQuality && opts.sdrCaps.nvencH264TF == sdrCapUnset:
		opts.sdrCaps.nvencH264TF = sdrCapFlag(nvencH264TFSupported(ctx, bin, opts.HWDevice))
	case codec == transcodeCodecHEVC && preset == TranscodePresetBalanced && opts.sdrCaps.nvencHEVCSplitEnc == sdrCapUnset:
		opts.sdrCaps.nvencHEVCSplitEnc = sdrCapFlag(nvencHEVCSplitEncodeSupported(ctx, bin, opts.HWDevice))
	case codec == transcodeCodecHEVC && preset == TranscodePresetQuality && opts.sdrCaps.nvencHEVCQualityTF == sdrCapUnset:
		opts.sdrCaps.nvencHEVCQualityTF = sdrCapFlag(nvencHEVCQualityTFSupported(ctx, bin, opts.HWDevice))
	}
	return opts, ctx.Err()
}

func resolveVideoToolboxSDRCapabilities(ctx context.Context, opts TranscodeOpts, bin string) (TranscodeOpts, error) {
	if opts.ToneMapMode == "" && opts.sdrCaps.siloScaleVT == sdrCapUnset {
		opts.sdrCaps.siloScaleVT = sdrCapFlag(siloScaleVTSupported(ctx, bin))
		if err := ctx.Err(); err != nil {
			return opts, err
		}
	}
	if !opts.preparedFileEncode && !opts.softwareEncode && opts.sdrCaps.vtVBR == sdrCapUnset {
		opts.sdrCaps.vtVBR = sdrCapFlag(vtVBRSupported(ctx, bin))
	}
	return opts, ctx.Err()
}

// resolveSDRCapabilities fills any unset SDR capability fields lazily when
// buildFFmpegArgs or buildPrepareFileArgs is invoked directly without
// StartTranscode/PrepareFile. Decisions already recorded by
// resolveSDRCapabilitiesContext are kept intact.
func resolveSDRCapabilities(opts TranscodeOpts) TranscodeOpts {
	resolved, _ := resolveSDRCapabilitiesContext(context.Background(), opts)
	return resolved
}

func siloScaleActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.siloScale {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return siloScaleSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath))
	}
}

func siloScaleCUDAActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.siloScaleCUDA {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return siloScaleCUDASupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath))
	}
}

func siloScaleVTActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.siloScaleVT {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return siloScaleVTSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath))
	}
}

func vtVBRActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.vtVBR {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return vtVBRSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath))
	}
}

func qsvVMEActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.qsvVME {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return qsvSupportsVME(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
	}
}

func intelLowPowerActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.intelLowPower {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return intelLowPowerForMode(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts, effectiveTargetVideoCodec(opts))
	}
}

func qsvNativeDecoderActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.qsvNativeDec {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return qsvNativeDecoderSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), qsvNativeInputDecoder(opts.SourceVideoCodec))
	}
}

func qsvVPPActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.qsvVPP {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		hasVPP, _ := qsvVPPCapabilities(context.Background(), ResolveFFmpegPath(opts.FFmpegPath))
		return hasVPP
	}
}

func qsvVPPVEActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.qsvVPPVE {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		_, hasVE := qsvVPPCapabilities(context.Background(), ResolveFFmpegPath(opts.FFmpegPath))
		return hasVE
	}
}

func nvencH264TFActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.nvencH264TF {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return nvencH264TFSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
	}
}

func nvencHEVCQualityTFActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.nvencHEVCQualityTF {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return nvencHEVCQualityTFSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
	}
}

func nvencHEVCSplitEncodeActive(opts TranscodeOpts) bool {
	switch opts.sdrCaps.nvencHEVCSplitEnc {
	case sdrCapYes:
		return true
	case sdrCapNo:
		return false
	default:
		return nvencHEVCSplitEncodeSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
	}
}

func supportsSiloScale(ctx context.Context, bin string) bool {
	return ffmpegHasCachedFilter(ctx, bin, siloScaleFilterName)
}

func supportsSiloScaleCUDA(ctx context.Context, bin string) bool {
	return ffmpegHasCachedFilter(ctx, bin, siloScaleCUDAFilterName)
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
	if device == "" || (active > 1 && !arc) || !ffmpegHasCachedFilter(ctx, bin, siloScaleOpenCLFilterName) {
		return sdrCapNo, false
	}
	// Check the transfer and download on this driver, not just the listing.
	format := tonemap.SurfaceDownloadPixelFormat(opts.SourceVideoBitDepth)
	probe := hwBackendProbe{
		commandCount: 1,
		run: func(probeCtx context.Context, path, dev string, timeout time.Duration) hwProbeResult {
			args := []string{ffmpegFlagHideBanner, ffmpegFlagLogLevel, ffmpegLogLevelError}
			args = append(args, tonemap.QSVInitDeviceArgs(dev)...)
			args = append(args, "-init_hw_device", "opencl=ocl@va", "-filter_hw_device", "va",
				"-f", ffmpegInputFormatLavfiV3, "-i", "color=s=256x128:d=0.04",
				videoFilterOption, "format="+format+",hwupload,"+qsvSubtitleScaleFilter(format, 128, 64),
				"-an", ffmpegVideoFramesArg, "1", "-f", ffmpegNullMuxer, "-")
			output, err := runFFmpegProbe(probeCtx, timeout, path, args...)
			if err != nil {
				return hwProbeResult{reason: FormatFFmpegProbeFailure(err, output)}
			}
			return hwProbeResult{available: true}
		},
	}
	available, _ := cachedHardwareProbeContext(ctx, "qsv:subtitle_scale:"+format, bin, device, probe)
	return sdrCapFlag(available), available && arc
}

func supportsSiloScaleVT(ctx context.Context, bin string) bool {
	return ffmpegHasCachedFilter(ctx, bin, siloScaleVTFilterName)
}

func ffmpegHasCachedFilter(ctx context.Context, bin, filterName string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	gen := hwProbeGeneration()
	key := hwProbeCacheKey(gen, bin, "sdr_filters", "")
	now := hwProbeNow()

	sdrCapCacheMu.Lock()
	if entry, ok := sdrFilterListCache[key]; ok && (entry.definite || now.Before(entry.expiresAt)) {
		sdrCapCacheMu.Unlock()
		return len(entry.output) > 0 && tonemap.FilterListingHas(entry.output, filterName)
	}
	sdrCapCacheMu.Unlock()

	if ctx.Err() != nil {
		return false
	}

	ch := sdrCapProbeFlight.DoChan("filters\x00"+key, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.Background(), hwProbeCommandTimeout)
		defer cancel()
		out, err := runFFmpegProbe(probeCtx, hwProbeCommandTimeout, bin, ffmpegFlagHideBanner, "-filters")
		entry := sdrFilterCacheEntry{
			output:   out,
			definite: err == nil,
		}
		if !entry.definite {
			entry.output = nil
			entry.expiresAt = hwProbeNow().Add(hwProbeNegativeTTL)
		}
		publishSDRCacheEntry(gen, func() {
			sdrFilterListCache[key] = entry
		})
		return entry.output, nil
	})
	select {
	case res := <-ch:
		output, _ := res.Val.([]byte)
		return len(output) > 0 && tonemap.FilterListingHas(output, filterName)
	case <-ctx.Done():
		return false
	}
}

func decoderListingHas(output []byte, decoderName string) bool {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[0], "V") && fields[1] == decoderName {
			return true
		}
	}
	return false
}

func supportsQSVNativeDecoder(ctx context.Context, bin, decoderName string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	gen := hwProbeGeneration()
	key := hwProbeCacheKey(gen, bin, "sdr_decoders", "")
	now := hwProbeNow()

	sdrCapCacheMu.Lock()
	if entry, ok := sdrDecoderListCache[key]; ok && (entry.definite || now.Before(entry.expiresAt)) {
		sdrCapCacheMu.Unlock()
		return len(entry.output) > 0 && decoderListingHas(entry.output, decoderName)
	}
	sdrCapCacheMu.Unlock()

	if ctx.Err() != nil {
		return false
	}

	ch := sdrCapProbeFlight.DoChan("decoders\x00"+key, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.Background(), hwProbeCommandTimeout)
		defer cancel()
		out, err := runFFmpegProbe(probeCtx, hwProbeCommandTimeout, bin, ffmpegFlagHideBanner, "-decoders")
		entry := sdrFilterCacheEntry{
			output:   out,
			definite: err == nil,
		}
		if !entry.definite {
			entry.output = nil
			entry.expiresAt = hwProbeNow().Add(hwProbeNegativeTTL)
		}
		publishSDRCacheEntry(gen, func() {
			sdrDecoderListCache[key] = entry
		})
		return entry.output, nil
	})
	select {
	case res := <-ch:
		output, _ := res.Val.([]byte)
		return len(output) > 0 && decoderListingHas(output, decoderName)
	case <-ctx.Done():
		return false
	}
}

// parseQSVVPPCapabilities inspects `ffmpeg -hide_banner -h filter=vpp_qsv`
// output and reports whether vpp_qsv is compiled in and whether its
// `scale_mode` option registers the oneVPL `ve` mode.
func parseQSVVPPCapabilities(output []byte) (hasVPP, hasVE bool) {
	text := string(output)
	if !strings.Contains(text, "Filter vpp_qsv") {
		return false, false
	}
	hasVPP = true
	inScaleMode := false
	scaleModeIndent := 0
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		indent := len(line) - len(trimmed)
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			inScaleMode = false
			continue
		}
		if fields[0] == "scale_mode" {
			inScaleMode = true
			scaleModeIndent = indent
			continue
		}
		if inScaleMode {
			if indent <= scaleModeIndent {
				inScaleMode = false
				continue
			}
			if fields[0] == "ve" {
				hasVE = true
				break
			}
		}
	}
	return hasVPP, hasVE
}

func probeQSVVPPCapabilities(ctx context.Context, bin string) (hasVPP, hasVE bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	gen := hwProbeGeneration()
	key := hwProbeCacheKey(gen, bin, "sdr_qsv_vpp", "")
	now := hwProbeNow()

	sdrCapCacheMu.Lock()
	if entry, ok := sdrQSVVPPCache[key]; ok && (entry.definite || now.Before(entry.expiresAt)) {
		sdrCapCacheMu.Unlock()
		return entry.hasVPP, entry.hasVE
	}
	sdrCapCacheMu.Unlock()

	if ctx.Err() != nil {
		return false, false
	}

	ch := sdrCapProbeFlight.DoChan("qsv_vpp\x00"+key, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.Background(), hwProbeCommandTimeout)
		defer cancel()
		out, err := runFFmpegProbe(probeCtx, hwProbeCommandTimeout, bin, ffmpegFlagHideBanner, "-h", "filter=vpp_qsv")
		vpp, ve := parseQSVVPPCapabilities(out)
		entry := sdrQSVVPPCacheEntry{
			hasVPP:   vpp,
			hasVE:    ve,
			definite: err == nil,
		}
		if !entry.definite {
			entry.hasVPP = false
			entry.hasVE = false
			entry.expiresAt = hwProbeNow().Add(hwProbeNegativeTTL)
		}
		publishSDRCacheEntry(gen, func() {
			sdrQSVVPPCache[key] = entry
		})
		return entry, nil
	})
	select {
	case res := <-ch:
		entry, _ := res.Val.(sdrQSVVPPCacheEntry)
		return entry.hasVPP, entry.hasVE
	case <-ctx.Done():
		return false, false
	}
}

// supportsVideoToolboxVBR reports whether the FFmpeg binary's VideoToolbox
// encoder exposes Silo FFmpeg's -vbr, -lookahead, and -vbv_buf_dur options
// (v8.1.3-silo6+). Cached per FFmpeg binary identity until
// InvalidateHWProbeCache.
func supportsVideoToolboxVBR(ctx context.Context, bin string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	gen := hwProbeGeneration()
	key := hwProbeCacheKey(gen, bin, "sdr_vt_vbr", "")
	now := hwProbeNow()

	sdrCapCacheMu.Lock()
	if entry, ok := sdrVTVBRCache[key]; ok && (entry.definite || now.Before(entry.expiresAt)) {
		sdrCapCacheMu.Unlock()
		return entry.value
	}
	sdrCapCacheMu.Unlock()

	if ctx.Err() != nil {
		return false
	}

	ch := sdrCapProbeFlight.DoChan("vt_vbr\x00"+key, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.Background(), hwProbeCommandTimeout)
		defer cancel()
		out, err := runFFmpegProbe(probeCtx, hwProbeCommandTimeout, bin, ffmpegFlagHideBanner, "-h", "encoder=h264_videotoolbox")
		text := string(out)
		supported := err == nil &&
			strings.Contains(text, "-vbr") &&
			strings.Contains(text, "-lookahead") &&
			strings.Contains(text, "-vbv_buf_dur")
		entry := sdrBoolCacheEntry{
			value:    supported,
			definite: err == nil,
		}
		if !entry.definite {
			entry.expiresAt = hwProbeNow().Add(hwProbeNegativeTTL)
		}
		publishSDRCacheEntry(gen, func() {
			sdrVTVBRCache[key] = entry
		})
		return supported, nil
	})
	select {
	case res := <-ch:
		supported, _ := res.Val.(bool)
		return supported
	case <-ctx.Done():
		return false
	}
}

// probeQSVSupportsVME runs a 1-frame h264_qsv -low_power 0 smoke encode on the
// selected Intel render device to distinguish dual-mode VME + VDENC iGPUs
// (Gen12/13/14 UHD Graphics, which log "VDENC: OFF") from VDENC-only Arc dGPUs
// and Xe-LPG parts (which silently override to VDENC and log "VDENC: ON").
// Both definite true (VME iGPU) and definite false (VDENC-only Arc dGPU) are
// cached until InvalidateHWProbeCache.
func probeQSVSupportsVME(ctx context.Context, bin, hwDevice string) bool {
	timeout := hwProbeCommandTimeout
	return probeQSVEncoder(ctx, bin, hwDevice, func(args ...string) ([]byte, error) {
		return runFFmpegProbe(context.Background(), timeout, bin, args...)
	}).value
}

// A successful encode warms the device even when the driver reports VDENC.
// Share the same probe and device cache with the first playback request.
// Each caller owns its wait. The caller that starts the command supplies
// its deadline, shared with any warmup fallback on the same device.
func probeQSVEncoder(ctx context.Context, bin, hwDevice string, run func(...string) ([]byte, error)) sdrBoolCacheEntry {
	if ctx == nil {
		ctx = context.Background()
	}
	device := PickRenderDevice(hwDevice)
	if device == "" {
		device = defaultRenderDevicePath
	}
	gen := hwProbeGeneration()
	key := hwProbeCacheKey(gen, bin, "sdr_qsv_vme", device)
	now := hwProbeNow()

	sdrCapCacheMu.Lock()
	if entry, ok := sdrQSVVMECache[key]; ok && (entry.definite || now.Before(entry.expiresAt)) {
		sdrCapCacheMu.Unlock()
		return entry
	}
	sdrCapCacheMu.Unlock()

	if ctx.Err() != nil {
		return sdrBoolCacheEntry{}
	}

	// Count the QSV smoke encode as an in-flight hardware probe before
	// dispatching DoChan, matching cachedHardwareProbeContext so a canceled
	// caller cannot release its GPU claim and allow a concurrent re-probe to
	// collide with the still-running QSV encode.
	hwProbesInFlight.Add(1)
	ch := sdrCapProbeFlight.DoChan("qsv_vme\x00"+key, func() (any, error) {
		sdrCapCacheMu.Lock()
		cached, ok := sdrQSVVMECache[key]
		sdrCapCacheMu.Unlock()
		if ok && (cached.definite || hwProbeNow().Before(cached.expiresAt)) {
			return cached, nil
		}
		out, err := run(qsvVMESmokeArgs(device)...)
		outStr := string(out)
		// Arc DG2 / Alchemist exits 0 even with -low_power 0, silently switching
		// to VDENC and logging "VDENC: ON" at verbose level. Dual-mode VME iGPUs
		// exit 0 and log "VDENC: OFF".
		hasVME := err == nil && !strings.Contains(outStr, "VDENC: ON")
		entry := sdrBoolCacheEntry{
			value:    hasVME,
			definite: err == nil,
		}
		if !entry.definite {
			entry.expiresAt = hwProbeNow().Add(hwProbeNegativeTTL)
		}
		publishSDRCacheEntry(gen, func() {
			sdrQSVVMECache[key] = entry
		})
		return entry, nil
	})

	select {
	case res := <-ch:
		hwProbesInFlight.Add(-1)
		entry, _ := res.Val.(sdrBoolCacheEntry)
		return entry
	case <-ctx.Done():
		go func() {
			<-ch
			hwProbesInFlight.Add(-1)
		}()
		return sdrBoolCacheEntry{}
	}
}

func qsvVMESmokeArgs(device string) []string {
	base := hardwareSmokeEncodeArgs(transcodeHWQSV, device)
	sink := base[len(base)-3:] // -f null -
	args := append([]string{}, base[:len(base)-3]...)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == ffmpegLogLevelArg {
			args[i+1] = "verbose"
			break
		}
	}
	args = append(args, "-low_power", "0")
	return append(args, sink...)
}

// A driver can support constant quality on its low power entry point
// while only the regular encoder accepts capped VBR or CBR.
func intelLowPowerForMode(ctx context.Context, bin string, opts TranscodeOpts, codec string) bool {
	mode := opts.vaapiRateControl
	if opts.HWAccel == transcodeHWQSV && opts.TargetBitrateKbps > 0 {
		mode = vaapiRateControlVBR
	}
	return intelLowPowerSupported(ctx, bin, opts.HWAccel, codec, opts.HWDevice, mode)
}

// probeIntelLowPower smoke-tests h264/hevc on QSV or VAAPI with -low_power 1
// on the selected render device. Intel Broadwell (Gen8) lacks H.264 VDENC and
// Gen9 (Skylake/Kaby Lake/Coffee Lake) lacks HEVC VDENC; both support those
// codecs via VME and reject -low_power 1.
func probeIntelLowPower(ctx context.Context, bin, hwAccel, codec, hwDevice, mode string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if hwAccel != transcodeHWQSV && hwAccel != transcodeHWVAAPI {
		return false
	}
	normCodec := strings.ToLower(strings.TrimSpace(codec))
	if normCodec != transcodeCodecHEVC {
		normCodec = transcodeCodecH264
	}
	device := PickRenderDevice(hwDevice)
	if device == "" {
		device = defaultRenderDevicePath
	}
	probe := hwBackendProbe{
		commandCount: 1,
		run: func(probeCtx context.Context, path, dev string, timeout time.Duration) hwProbeResult {
			output, err := runFFmpegProbe(probeCtx, timeout, path, intelLowPowerSmokeArgs(hwAccel, normCodec, dev, mode)...)
			if err != nil {
				return hwProbeResult{reason: FormatFFmpegProbeFailure(err, output)}
			}
			return hwProbeResult{available: true}
		},
	}
	available, _ := cachedHardwareProbeContext(ctx, hwAccel+":sdr_"+normCodec+"_low_power:"+mode, bin, device, probe)
	return available
}

func intelLowPowerSmokeArgs(hwAccel, codec, device, mode string) []string {
	base := hardwareSmokeEncodeArgs(hwAccel, device)
	sink := base[len(base)-3:] // -f null -
	args := append([]string{}, base[:len(base)-3]...)
	profile := "high"
	if codec == transcodeCodecHEVC {
		oldEnc := hardwareEncoder(hwAccel)
		hevcEnc := "hevc_" + hwAccel
		for i := range args {
			if args[i] == oldEnc {
				args[i] = hevcEnc
			}
		}
		profile = hevcMainProfileV3
	}
	args = append(args, "-profile:v", profile, "-low_power", "1")
	if mode != "" {
		if hwAccel == transcodeHWQSV {
			args = appendQSVVBRArgs(args, 2000)
		} else {
			args = appendCappedVBRArgs(append(args, "-rc_mode", mode), 2000)
		}
	}
	return append(args, sink...)
}

func probeNVENCH264TF(ctx context.Context, bin, hwDevice string) bool {
	return probeNVENCFeature(ctx, nvencH264TFProbeBackend, bin, hwDevice, encoderH264NVENC,
		"-preset", "p7", "-profile:v", "high", "-bf", "4", "-tf_level", "4")
}

func probeNVENCHEVCQualityTF(ctx context.Context, bin, hwDevice string) bool {
	return probeNVENCFeature(ctx, nvencHEVCQualityTFProbeBackend, bin, hwDevice, "hevc_nvenc",
		"-preset", "p7", "-tune", "hq", "-profile:v", "main",
		"-multipass", "qres", "-rc-lookahead", "20", "-lookahead_level", "3",
		"-bf", "4", "-tf_level", "4")
}

func probeNVENCHEVCSplitEncode(ctx context.Context, bin, hwDevice string) bool {
	return probeNVENCFeature(ctx, nvencHEVCSplitEncProbeBackend, bin, hwDevice, "hevc_nvenc",
		"-preset", "p4", "-profile:v", "main", "-split_encode_mode", "2")
}

func probeNVENCFeature(ctx context.Context, cacheBackend, bin, hwDevice, encoder string, extraArgs ...string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	device := ParseHWDeviceSet(hwDevice).First()
	if device != "" && !isCUDADeviceIdentity(device) {
		return false
	}
	probe := hwBackendProbe{
		commandCount: 1,
		run: func(probeCtx context.Context, path, dev string, timeout time.Duration) hwProbeResult {
			output, err := runFFmpegProbe(probeCtx, timeout, path, nvencFeatureSmokeArgs(dev, encoder, extraArgs...)...)
			if err != nil {
				return hwProbeResult{reason: FormatFFmpegProbeFailure(err, output)}
			}
			// silo-ffmpeg v8.1.3-silo6 softly downgrades unsupported Blackwell/Ada
			// options with a warning instead of failing init; treat a soft
			// downgrade as unsupported so higher-level presets only activate
			// when hardware genuinely supports the probed features.
			outStr := string(output)
			if nvencOutputWasSoftDowngraded(outStr) {
				// A reported engine count is a device property. A failed
				// capability query can report zero, so keep that case retryable.
				fixed := strings.Contains(outStr, "requires >1 NVENC engine (device reports 1)") ||
					strings.Contains(outStr, "exceeds available NVENC engines")
				return hwProbeResult{reason: strings.TrimSpace(outStr), hardwareLimit: fixed}
			}
			return hwProbeResult{available: true}
		},
	}
	available, _ := cachedHardwareProbeContext(ctx, cacheBackend, bin, device, probe)
	return available
}

func nvencOutputWasSoftDowngraded(output string) bool {
	return strings.Contains(output, "not supported by the device") ||
		strings.Contains(output, "requires >1 NVENC engine") ||
		strings.Contains(output, "exceeds available NVENC engines")
}

func nvencFeatureSmokeArgs(device, encoder string, extraArgs ...string) []string {
	base := hardwareSmokeEncodeArgs(transcodeHWNVENC, device)
	sink := base[len(base)-3:] // -f null -
	args := append([]string{}, base[:len(base)-3]...)
	for i := range args {
		if i+1 < len(args) && args[i] == ffmpegLogLevelArg {
			args[i+1] = "warning"
		}
		if args[i] == encoderH264NVENC {
			args[i] = encoder
		}
	}
	args = append(args, extraArgs...)
	return append(args, sink...)
}
