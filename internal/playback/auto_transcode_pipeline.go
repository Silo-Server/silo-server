package playback

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
)

type autoTranscodeStage uint8

const (
	// autoTranscodeFullHardware decodes and encodes on the GPU.
	autoTranscodeFullHardware autoTranscodeStage = iota
	// autoTranscodeMixed decodes on the CPU and encodes on the GPU.
	autoTranscodeMixed
	// autoTranscodeSoftware decodes and encodes on the CPU.
	autoTranscodeSoftware
)

// MaxAutoTranscodeStartupStages counts full manifest waits. The hardware
// stage can start two extra processes, one for each optional subtitle
// filter, but they share its deadline.
const MaxAutoTranscodeStartupStages = int(autoTranscodeSoftware) + 1
const MaxAutoTranscodeStartupAttempts = MaxAutoTranscodeStartupStages + 2

const (
	autoTranscodePreferenceTTL  = 15 * time.Minute
	maxAutoTranscodePreferences = 256
)

type autoTranscodePreference struct {
	stage       autoTranscodeStage
	avoidDevice string
	expiresAt   time.Time
}

// autoTranscodePipelineCache remembers, per source file and executable recipe,
// the fallback stage that last produced a playable manifest.
type autoTranscodePipelineCache struct {
	mu        sync.Mutex
	preferred map[string]autoTranscodePreference
	now       func() time.Time
}

var sharedAutoTranscodePipelineCache = newAutoTranscodePipelineCache()

// AutoTranscodePipeline walks progressively safer execution paths for a video
// transcode under playback.hw_accel=auto: GPU decode and encode, CPU decode
// with GPU encode, then CPU decode and encode. A fallback that produced a
// manifest is remembered briefly for the same file, so repeated starts skip
// the path that just failed without permanently hiding a recovered GPU or
// affecting unrelated media.
//
// A pipeline belongs to one startup and is not safe for concurrent use; the
// shared successful-path cache behind it is.
type AutoTranscodePipeline struct {
	base     TranscodeOpts
	cache    *autoTranscodePipelineCache
	cacheKey string
	stages   []autoTranscodeStage
	index    int
	enabled  bool
	advanced bool

	// A fresh catalog start may run the decoder check during launch.
	// Direct callers of Current still get a verified path.
	confirmHigh10 func() bool
}

// NewCatalogAutoTranscodePipeline reconsiders a catalog profile's CPU
// decode default for a fresh local start at the beginning of a file.
// Frozen plans, workers and reconstructed sessions use NewAutoTranscodePipeline.
func NewCatalogAutoTranscodePipeline(ctx context.Context, opts TranscodeOpts) *AutoTranscodePipeline {
	if ctx == nil {
		ctx = context.Background()
	}
	p := NewAutoTranscodePipeline(ctx, opts)
	if !p.Enabled() || p.base.HWAccel != transcodeHWNVENC || !high10NVDECCandidate(p.base) {
		return p
	}
	if _, preferred := p.cache.get(p.cacheKey); preferred {
		return p
	}
	base := p.base
	if !checkHigh10Source(ctx, &base) {
		return p
	}
	base.SoftwareVideoDecode = false
	base.sdrCaps.siloScaleCUDA = sdrCapYes
	candidate := newResolvedAutoTranscodePipeline(base, p.cache)
	if base.high10ProbeKey != "" && candidate.stages[candidate.index] == autoTranscodeFullHardware {
		candidate.confirmHigh10 = func() bool {
			return supportsHigh10NVDEC(ctx, base.FFmpegPath, base.HWDevice) && base.high10SourceCurrent(ctx)
		}
	}
	return candidate
}

// NewAutoTranscodePipeline resolves auto once and prepares the fallback order.
// It launches no FFmpeg process: the real manifest startup validates each
// path. The pipeline is enabled only for a video transcode (not copy) without
// tone mapping whose configured acceleration is auto and resolves to a
// hardware backend. A disabled pipeline returns opts unchanged from Current,
// so the request starts exactly as it would without the pipeline.
func NewAutoTranscodePipeline(ctx context.Context, opts TranscodeOpts) *AutoTranscodePipeline {
	return newAutoTranscodePipeline(ctx, opts, sharedAutoTranscodePipelineCache)
}

func newAutoTranscodePipeline(ctx context.Context, opts TranscodeOpts, cache *autoTranscodePipelineCache) *AutoTranscodePipeline {
	pipeline := &AutoTranscodePipeline{base: opts, cache: cache}
	if !strings.EqualFold(strings.TrimSpace(opts.HWAccel), hwAccelAuto) ||
		opts.ToneMapMode != "" ||
		skipsVideoHardware(opts) {
		return pipeline
	}
	// Resolve with the mixed-NVENC permission so a source that already needs
	// CPU decode still resolves to NVENC rather than to the libx264 fallback
	// an explicit NVENC setting takes.
	candidate := opts
	candidate.HWAccel = hwAccelAuto
	candidate.nvencSoftwareDecode = true
	normalized := normalizeTranscodeOptsContext(ctx, candidate)
	if !isHardwareTranscodeBackend(normalized.HWAccel) {
		return pipeline
	}
	return newResolvedAutoTranscodePipeline(normalized, cache)
}

const high10AVCProfile = "high10"

func high10NVDECCandidate(opts TranscodeOpts) bool {
	if opts.SourceVideoBitDepth != 10 || normalizeCodecV3(opts.SourceVideoCodec) != transcodeCodecH264 {
		return false
	}
	height, scaled := scaleTargetHeight(opts.TargetResolution)
	return opts.FastStart && !opts.Reconstructed && opts.SeekSeconds == 0 && opts.StreamOriginSeconds == 0 &&
		opts.StartSegmentNumber == 0 && !opts.CopySeekAnchorResolved && !opts.KeyframePlanResume && opts.KeyframePlanTimeline == nil &&
		!opts.preparedFileEncode && !opts.gpuDecodeFailed && !opts.softwareEncode &&
		opts.ToneMapMode == "" && !opts.SubtitleBurnIn && opts.SourceVideoProgressive &&
		NormalizeTranscodePreset(opts.TranscodePreset) == TranscodePresetBalanced &&
		normalizeVideoProfile(opts.SourceVideoProfile) == high10AVCProfile &&
		opts.SourceVideoWidth >= 144 && opts.SourceVideoWidth <= 4096 && opts.SourceVideoWidth%2 == 0 &&
		opts.SourceVideoHeight >= 144 && opts.SourceVideoHeight <= 4096 && opts.SourceVideoHeight%2 == 0 &&
		scaled && height < opts.SourceVideoHeight && opts.TargetBitrateKbps > 0 &&
		effectiveTargetVideoCodec(opts) == transcodeCodecH264 && !fspath.IsRelayed(opts.InputPath)
}

const maxHigh10SourceCacheEntries = 512

type high10SourceCacheKey struct {
	ffprobePath string
	inputPath   string
	size        int64
	modTimeNS   int64
	width       int
	height      int
	probeGen    uint64
}

var (
	high10SourceCacheMu sync.RWMutex
	high10SourceCache   = make(map[high10SourceCacheKey]bool)
	high10SourceFlight  singleflight.Group
)

// Keep original CPU sizing for a rotated first frame. Do the same for
// unknown formats and stale dimensions, including when
// the scanner has no rotation field. Read one frame for H.264 display SEI.
func checkHigh10Source(ctx context.Context, opts *TranscodeOpts) bool {
	// A known decoder failure applies to every file on this device. Only
	// run a cold device probe after validating the source below.
	if _, unavailable := high10NVDECStatus(opts.FFmpegPath, opts.HWDevice); unavailable {
		return false
	}
	if opts.sdrCaps.siloScaleCUDA == sdrCapNo || !supportsHigh10CUDAFilters(ctx, opts.FFmpegPath) {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, hwProbeCommandTimeout)
	defer cancel()
	source, err := fspath.StatContext(probeCtx, opts.InputPath)
	if err != nil || !source.Mode().IsRegular() {
		return false
	}
	ffprobePath := mediaprobe.FFprobePathFromFFmpeg(opts.FFmpegPath)
	cacheKey := high10SourceCacheKey{
		ffprobePath: ffprobePath,
		inputPath:   opts.InputPath,
		size:        source.Size(),
		modTimeNS:   source.ModTime().UnixNano(),
		width:       opts.SourceVideoWidth,
		height:      opts.SourceVideoHeight,
		probeGen:    hwProbeGeneration(),
	}
	high10SourceCacheMu.RLock()
	cachedOK, cached := high10SourceCache[cacheKey]
	high10SourceCacheMu.RUnlock()
	if !cached {
		flightKey := strings.Join([]string{
			cacheKey.ffprobePath,
			cacheKey.inputPath,
			strconv.FormatInt(cacheKey.size, 10),
			strconv.FormatInt(cacheKey.modTimeNS, 10),
			strconv.Itoa(cacheKey.width),
			strconv.Itoa(cacheKey.height),
			strconv.FormatUint(cacheKey.probeGen, 10),
		}, "\x00")
		v, _, _ := high10SourceFlight.Do(flightKey, func() (any, error) {
			high10SourceCacheMu.RLock()
			if ok, hit := high10SourceCache[cacheKey]; hit {
				high10SourceCacheMu.RUnlock()
				return ok, nil
			}
			high10SourceCacheMu.RUnlock()

			args := append(localMediaInputRestrictions(),
				"-v", "error", "-threads", "1", "-select_streams", "V:0", "-read_intervals", "%+#1",
				"-show_entries", "stream=codec_name,profile,pix_fmt,width,height,field_order,color_range,color_space,color_transfer,color_primaries:stream_side_data=side_data_type:frame=width,height,pix_fmt,color_range,color_space,color_transfer,color_primaries:frame_side_data=side_data_type",
				"-of", "json", "-i", opts.InputPath)
			data, probeErr := fspath.CommandContext(probeCtx, ffprobePath, args...).Output()
			var media struct {
				Streams []mediaprobe.Stream `json:"streams"`
				Frames  []mediaprobe.Stream `json:"frames"`
			}
			ok := false
			if probeErr == nil && json.Unmarshal(data, &media) == nil && len(media.Streams) == 1 && len(media.Frames) == 1 {
				stream, frame := media.Streams[0], media.Frames[0]
				if high10SDR(stream) && high10SDR(frame) &&
					stream.CodecName == transcodeCodecH264 && normalizeVideoProfile(stream.Profile) == high10AVCProfile &&
					stream.Width == opts.SourceVideoWidth && stream.Height == opts.SourceVideoHeight &&
					frame.Width == stream.Width && frame.Height == stream.Height && stream.FieldOrder == "progressive" {
					hasDisplayMatrix := false
					for _, sd := range append(stream.SideDataList, frame.SideDataList...) {
						// FFprobe names a stream matrix "Display Matrix" and a decoded
						// H.264 orientation message "3x3 displaymatrix".
						if strings.EqualFold(sd.SideDataType, "Display Matrix") || strings.EqualFold(sd.SideDataType, "3x3 displaymatrix") {
							hasDisplayMatrix = true
							break
						}
					}
					ok = !hasDisplayMatrix
				}
			}
			if probeCtx.Err() == nil {
				high10SourceCacheMu.Lock()
				if len(high10SourceCache) >= maxHigh10SourceCacheEntries {
					clear(high10SourceCache)
				}
				high10SourceCache[cacheKey] = ok
				high10SourceCacheMu.Unlock()
			}
			return ok, nil
		})
		cachedOK, _ = v.(bool)
	}
	if !cachedOK {
		return false
	}
	key, unavailable := high10NVDECStatus(opts.FFmpegPath, opts.HWDevice)
	if unavailable {
		return false
	}
	opts.high10ProbeKey = key
	opts.nvdecHigh10 = source
	return opts.high10SourceCurrent(ctx)
}

// A library refresh can replace the input while a cold CUDA check runs
// or between selection and the start of the child process.
func (opts *TranscodeOpts) high10SourceCurrent(ctx context.Context) bool {
	checkCtx, cancel := context.WithTimeout(ctx, hwProbeCommandTimeout)
	defer cancel()
	info, err := fspath.StatContext(checkCtx, opts.InputPath)
	seen := opts.nvdecHigh10
	return err == nil && seen != nil && fspath.SameFile(seen, info) &&
		info.Size() == seen.Size() && info.ModTime().Equal(seen.ModTime())
}

func (opts *TranscodeOpts) resetHigh10NVDEC() {
	if opts.nvdecHigh10 != nil {
		opts.nvdecHigh10 = nil
		opts.high10ProbeKey = ""
		opts.SoftwareVideoDecode = true
		opts.nvencSoftwareDecode = true
	}
}

// Limit the new conversion to the tested limited range SDR matrix.
// H.264 streams often specify a matrix without primaries or transfer.
func high10SDR(video mediaprobe.Stream) bool {
	const bt709 = "bt709"
	return video.PixFmt == "yuv420p10le" && video.ColorRange == "tv" && video.ColorSpace == bt709 &&
		(video.ColorTransfer == "" || video.ColorTransfer == bt709) &&
		(video.ColorPrimaries == "" || video.ColorPrimaries == bt709)
}

// NewResolvedAutoTranscodePipelineForTest builds an enabled pipeline as if
// auto had resolved to opts.HWAccel, backed by a private cache. Tests in other
// packages use it to exercise fallback wiring without host GPU probes.
func NewResolvedAutoTranscodePipelineForTest(opts TranscodeOpts) *AutoTranscodePipeline {
	return newResolvedAutoTranscodePipeline(resolveSoftwareVideoDecode(opts), newAutoTranscodePipelineCache())
}

// newResolvedAutoTranscodePipeline builds an enabled pipeline from options
// whose automatic backend is already resolved to a hardware encoder.
func newResolvedAutoTranscodePipeline(opts TranscodeOpts, cache *autoTranscodePipelineCache) *AutoTranscodePipeline {
	pipeline := &AutoTranscodePipeline{base: opts, cache: cache, enabled: true}
	if opts.SoftwareVideoDecode {
		// Source safety already rules out the hardware decoder.
		pipeline.stages = []autoTranscodeStage{autoTranscodeMixed, autoTranscodeSoftware}
	} else {
		pipeline.stages = []autoTranscodeStage{autoTranscodeFullHardware, autoTranscodeMixed, autoTranscodeSoftware}
	}
	pipeline.cacheKey = autoTranscodePipelineCacheKey(opts)
	if preferred, found := cache.get(pipeline.cacheKey); found {
		for index, stage := range pipeline.stages {
			if stage == preferred.stage {
				pipeline.index = index
				if stage != autoTranscodeSoftware {
					pipeline.base.AvoidHWDevice = preferred.avoidDevice
				}
				break
			}
		}
	}
	return pipeline
}

// Enabled reports whether this request can move to another execution path
// after its FFmpeg process exits before the first manifest.
func (pipeline *AutoTranscodePipeline) Enabled() bool {
	return pipeline != nil && pipeline.enabled
}

// Current returns the options for the current execution path. A disabled
// pipeline returns the options it was built from.
func (pipeline *AutoTranscodePipeline) Current() TranscodeOpts {
	return pipeline.current(false)
}

// Only StartReadyTranscode holds the playlist back until FFmpeg has
// proved rotation. Everyone else needs the standalone decoder check.
func (pipeline *AutoTranscodePipeline) current(inline bool) TranscodeOpts {
	if pipeline == nil {
		return TranscodeOpts{}
	}
	if verify := pipeline.confirmHigh10; verify != nil && !inline {
		// The source guard can already have forced CPU decode before
		// the first launch. Never rewind a later fallback stage.
		if pipeline.stages[pipeline.index] == autoTranscodeFullHardware && !verify() {
			pipeline.useHigh10SoftwareDecode()
		}
		pipeline.confirmHigh10 = nil
		pipeline.base.high10ProbeKey = ""
	}
	opts := pipeline.base
	if !pipeline.enabled {
		return opts
	}
	opts.nvencSoftwareDecode = false
	if pipeline.stages[pipeline.index] != autoTranscodeFullHardware {
		opts.nvdecHigh10 = nil
		opts.high10ProbeKey = ""
	}
	switch pipeline.stages[pipeline.index] {
	case autoTranscodeFullHardware:
		opts.SoftwareVideoDecode = false
	case autoTranscodeMixed:
		opts.SoftwareVideoDecode = true
		opts.nvencSoftwareDecode = true
	case autoTranscodeSoftware:
		opts.HWAccel = HWAccelNone
		opts.SoftwareVideoDecode = true
	}
	return opts
}

// Reject the provisional decoder without remembering a failure for this
// file. A standalone probe determines whether the device can be reused.
func (pipeline *AutoTranscodePipeline) useHigh10SoftwareDecode() {
	pipeline.base.resetHigh10NVDEC()
	*pipeline = *newResolvedAutoTranscodePipeline(pipeline.base, pipeline.cache)
}

// RetryOnCPUComposite keeps GPU decoding and retries just the failed
// subtitle stage, using the stock scaler or the CPU compositor. Each stage
// may fall back only once per pipeline, before AdvanceAfterFailure.
func (pipeline *AutoTranscodePipeline) RetryOnCPUComposite(cause error) bool {
	return pipeline.Enabled() && pipeline.base.retryGPUSubtitleFilter(cause)
}

// AdvanceAfterFailure selects the next safer path after FFmpeg exited before
// producing its first manifest. It must not be called for a process that is
// still running or for a StartTranscode error. A following hardware path
// avoids failedDevice, the concrete device the failed attempt ran on, when
// another configured device is available; the software path clears the hint.
func (pipeline *AutoTranscodePipeline) AdvanceAfterFailure(failedDevice string) bool {
	if !pipeline.Enabled() || pipeline.index+1 >= len(pipeline.stages) {
		return false
	}
	pipeline.index++
	pipeline.advanced = true
	if pipeline.stages[pipeline.index] == autoTranscodeSoftware {
		pipeline.base.AvoidHWDevice = ""
	} else {
		pipeline.base.AvoidHWDevice = strings.TrimSpace(failedDevice)
	}
	return true
}

// AdvanceAfterExit skips an identical retry when the selected device
// already required CPU decoding, for example for a Radeon bitmap overlay.
// A second configured GPU can still run the mixed stage.
func (pipeline *AutoTranscodePipeline) AdvanceAfterExit(failed TranscodeOpts) bool {
	return pipeline.AdvanceAfterFailure(failed.HWDevice) && pipeline.selectDistinctRetry(failed)
}

// Device selection can move an attempt to CPU decode or full software
// after the pipeline was built. In that case a mixed retry needs a
// different GPU. Do not repeat an exhausted software fallback.
func (pipeline *AutoTranscodePipeline) selectDistinctRetry(failed TranscodeOpts) bool {
	if pipeline.stages[pipeline.index] != autoTranscodeMixed {
		return failed.HWAccel != HWAccelNone
	}
	if !failed.SoftwareVideoDecode && failed.HWAccel != HWAccelNone {
		return true
	}
	devices := ParseHWDeviceSet(pipeline.base.HWDevice)
	if devices.Multi() && hwAccelBalancesRenderDevices(pipeline.base.HWAccel) {
		for _, device := range devices.balanceCandidates(pipeline.base.HWAccel) {
			if device != failed.HWDevice {
				pipeline.base.AvoidHWDevice = failed.HWDevice
				return true
			}
		}
	}
	return failed.HWAccel != HWAccelNone && pipeline.AdvanceAfterFailure(failed.HWDevice)
}

// RememberSuccess records the current path after its manifest was ready. A
// full-hardware success restores the default by removing any entry. A
// fallback found by this pipeline is cached; a start that merely reused the
// cached path does not extend it, so a recovered GPU is retried once the
// entry expires.
func (pipeline *AutoTranscodePipeline) RememberSuccess() {
	if !pipeline.Enabled() {
		return
	}
	stage := pipeline.stages[pipeline.index]
	switch {
	case stage == autoTranscodeFullHardware:
		pipeline.cache.remove(pipeline.cacheKey)
	case pipeline.advanced:
		pipeline.cache.put(pipeline.cacheKey, stage, pipeline.base.AvoidHWDevice)
	}
}

// newAutoTranscodePipelineCache returns an empty concurrency-safe cache.
func newAutoTranscodePipelineCache() *autoTranscodePipelineCache {
	return &autoTranscodePipelineCache{
		preferred: make(map[string]autoTranscodePreference),
		now:       time.Now,
	}
}

// get returns the unexpired preferred stage for a pipeline signature.
func (cache *autoTranscodePipelineCache) get(key string) (autoTranscodePreference, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	preference, found := cache.preferred[key]
	if !found {
		return autoTranscodePreference{}, false
	}
	if !cache.now().Before(preference.expiresAt) {
		delete(cache.preferred, key)
		return autoTranscodePreference{}, false
	}
	return preference, true
}

// put records the successful stage for a pipeline signature, evicting expired
// entries and then the oldest entry when the cache is full.
func (cache *autoTranscodePipelineCache) put(key string, stage autoTranscodeStage, avoidDevice string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	now := cache.now()
	for candidate, preference := range cache.preferred {
		if !now.Before(preference.expiresAt) {
			delete(cache.preferred, candidate)
		}
	}
	if _, exists := cache.preferred[key]; !exists && len(cache.preferred) >= maxAutoTranscodePreferences {
		cache.removeOldestLocked()
	}
	cache.preferred[key] = autoTranscodePreference{
		stage:       stage,
		avoidDevice: strings.TrimSpace(avoidDevice),
		expiresAt:   now.Add(autoTranscodePreferenceTTL),
	}
}

// remove restores full hardware as the default for a pipeline signature.
func (cache *autoTranscodePipelineCache) remove(key string) {
	cache.mu.Lock()
	delete(cache.preferred, key)
	cache.mu.Unlock()
}

// removeOldestLocked evicts the entry written first. Every entry shares one
// TTL, so the earliest expiry is the oldest write.
func (cache *autoTranscodePipelineCache) removeOldestLocked() {
	oldestKey := ""
	var oldestExpiry time.Time
	for key, preference := range cache.preferred {
		if oldestKey == "" || preference.expiresAt.Before(oldestExpiry) {
			oldestKey = key
			oldestExpiry = preference.expiresAt
		}
	}
	if oldestKey != "" {
		delete(cache.preferred, oldestKey)
	}
}

// isHardwareTranscodeBackend reports whether a resolved backend encodes on a GPU.
func isHardwareTranscodeBackend(hwAccel string) bool {
	switch hwAccel {
	case transcodeHWQSV, transcodeHWVAAPI, transcodeHWNVENC, transcodeHWVideoToolbox:
		return true
	default:
		return false
	}
}

// autoTranscodePipelineCacheKey keeps a fallback local to one source file and
// executable recipe. File-specific corruption or unusual stream metadata must
// never downgrade another title that happens to share the same codec label.
func autoTranscodePipelineCacheKey(opts TranscodeOpts) string {
	return strings.Join([]string{
		ffmpegIdentityKey(opts.FFmpegPath),
		strings.TrimSpace(opts.InputPath),
		opts.HWAccel,
		strings.Join(ParseHWDeviceSet(opts.HWDevice).List(), ","),
		normalizeCodecV3(opts.SourceVideoCodec),
		normalizeVideoProfile(opts.SourceVideoProfile),
		strconv.Itoa(opts.SourceVideoBitDepth),
		normalizeCodecV3(opts.TargetCodecVideo),
		strings.ToLower(strings.TrimSpace(opts.TargetResolution)),
		strconv.Itoa(opts.TargetBitrateKbps),
		strconv.FormatBool(opts.SubtitleBurnIn),
		normalizeCodecV3(opts.SubtitleCodec),
	}, "\x00")
}
