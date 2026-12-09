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
	siloScaleFilterName     = "silo_scale"
	siloScaleCUDAFilterName = "silo_scale_cuda"
	siloScaleVTFilterName   = "silo_scale_vt"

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
	siloScaleVT        uint8
	vtVBR              uint8
	qsvVME             uint8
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

var (
	sdrCapCacheMu      sync.Mutex
	sdrFilterListCache = make(map[string]sdrFilterCacheEntry)
	sdrVTVBRCache      = make(map[string]sdrBoolCacheEntry)
	sdrQSVVMECache     = make(map[string]sdrBoolCacheEntry)
	sdrCapProbeFlight  singleflight.Group

	// Runtime capability probe seams; tests replace these for fake FFmpeg paths
	// or to exercise silo4/5 vs silo6 / iGPU vs dGPU / pre-Blackwell fallbacks.
	siloScaleSupported            = supportsSiloScale
	siloScaleCUDASupported        = supportsSiloScaleCUDA
	siloScaleVTSupported          = supportsSiloScaleVT
	vtVBRSupported                = supportsVideoToolboxVBR
	qsvSupportsVME                = probeQSVSupportsVME
	nvencH264TFSupported          = probeNVENCH264TF
	nvencHEVCQualityTFSupported   = probeNVENCHEVCQualityTF
	nvencHEVCSplitEncodeSupported = probeNVENCHEVCSplitEncode
)

// invalidateSDRCapabilityCaches drops cached filter listings, VideoToolbox VBR
// encoder-help results, and QSV VME/VDENC verdicts. Called by
// InvalidateHWProbeCache.
func invalidateSDRCapabilityCaches() {
	sdrCapCacheMu.Lock()
	sdrFilterListCache = make(map[string]sdrFilterCacheEntry)
	sdrVTVBRCache = make(map[string]sdrBoolCacheEntry)
	sdrQSVVMECache = make(map[string]sdrBoolCacheEntry)
	sdrCapCacheMu.Unlock()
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
	codec := effectiveTargetVideoCodec(opts)
	if codec == codecCopyV3 {
		return opts, nil
	}
	bin := ResolveFFmpegPath(opts.FFmpegPath)
	effHW := opts.HWAccel
	if opts.softwareEncode {
		effHW = transcodeHWNone
	}
	if opts.ToneMapMode == "" && opts.sdrCaps.siloScale == sdrCapUnset &&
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
	case transcodeHWQSV, transcodeHWVAAPI:
		if opts.sdrCaps.qsvVME == sdrCapUnset {
			opts.sdrCaps.qsvVME = sdrCapFlag(qsvSupportsVME(ctx, bin, opts.HWDevice))
		}
		return opts, ctx.Err()
	case transcodeHWVideoToolbox:
		return resolveVideoToolboxSDRCapabilities(ctx, opts, bin)
	default:
		return opts, nil
	}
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
		sdrCapCacheMu.Lock()
		if hwProbeGeneration() == gen {
			sdrFilterListCache[key] = entry
		}
		sdrCapCacheMu.Unlock()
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
		sdrCapCacheMu.Lock()
		if hwProbeGeneration() == gen {
			sdrVTVBRCache[key] = entry
		}
		sdrCapCacheMu.Unlock()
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
		return entry.value
	}
	sdrCapCacheMu.Unlock()

	ch := sdrCapProbeFlight.DoChan("qsv_vme\x00"+key, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.Background(), hwProbeCommandTimeout)
		defer cancel()
		out, err := runFFmpegProbe(probeCtx, hwProbeCommandTimeout, bin, qsvVMESmokeArgs(device)...)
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
		sdrCapCacheMu.Lock()
		if hwProbeGeneration() == gen {
			sdrQSVVMECache[key] = entry
		}
		sdrCapCacheMu.Unlock()
		return hasVME, nil
	})

	select {
	case res := <-ch:
		hasVME, _ := res.Val.(bool)
		return hasVME
	case <-ctx.Done():
		return false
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

func probeNVENCH264TF(ctx context.Context, bin, hwDevice string) bool {
	return probeNVENCFeature(ctx, nvencH264TFProbeBackend, bin, hwDevice, "h264_nvenc",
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
				return hwProbeResult{reason: strings.TrimSpace(outStr)}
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
		if args[i] == "h264_nvenc" {
			args[i] = encoder
		}
	}
	args = append(args, extraArgs...)
	return append(args, sink...)
}
