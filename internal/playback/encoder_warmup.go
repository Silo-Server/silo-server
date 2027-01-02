package playback

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/procgroup"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"golang.org/x/sync/singleflight"
)

const (
	hardwareEncoderWarmupTimeout     = 3 * time.Second
	hardwareEncoderWarmupNegativeTTL = 15 * time.Second
	defaultRenderDevicePath          = "/dev/dri/renderD128"
	ffmpegHideBannerArg              = "-hide_banner"
	ffmpegLogLevelArg                = "-loglevel"
	ffmpegErrorLogLevel              = "error"
)

type hardwareEncoderWarmupCacheEntry struct {
	err       error
	expiresAt time.Time
}

type hardwareEncoderWarmupState struct {
	sync.Mutex
	entries map[string]hardwareEncoderWarmupCacheEntry
	group   singleflight.Group
}

func newHardwareEncoderWarmupState() *hardwareEncoderWarmupState {
	return &hardwareEncoderWarmupState{entries: make(map[string]hardwareEncoderWarmupCacheEntry)}
}

var hardwareEncoderWarmupCache = newHardwareEncoderWarmupState()

func invalidateHardwareEncoderWarmupCache() {
	hardwareEncoderWarmupCache.Lock()
	clear(hardwareEncoderWarmupCache.entries)
	hardwareEncoderWarmupCache.Unlock()
}

type hardwareEncoderWarmupRunner func(context.Context, string, ...string) ([]byte, error)

// WarmHardwareEncoder primes the configured encoder, FFmpeg filter/decoder
// capability listings, hardware feature/rate-control/HEVC probes, and
// tone-map capabilities (which also pre-populate persistent GPU shader caches)
// during server or transcode-node startup.
func WarmHardwareEncoder(ctx context.Context, ffmpegPath, configuredHWAccel, configuredHWDevice, preset string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ffmpegPath = ResolveFFmpegPath(ffmpegPath)
	backend := ResolveHWAccelWithFFmpegContext(ctx, configuredHWAccel, ffmpegPath, configuredHWDevice)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if backend == "" || backend == HWAccelNone {
		warmCPUAndToneMapCapabilities(ctx, ffmpegPath)
		return ctx.Err()
	}
	// Automatic NVENC detection already encoded H.264; skip repeating that
	// baseline smoke encode and go straight to warming remaining capabilities.
	if configuredHWAccel != HWAccelAuto || backend != transcodeHWNVENC {
		if err := warmHardwareEncoderCached(ctx, ffmpegPath, backend, configuredHWDevice, hardwareEncoderWarmupCache, runHardwareEncoderWarmup); err != nil {
			return err
		}
	}
	warmBackendCapabilities(ctx, ffmpegPath, backend, configuredHWDevice, preset)
	return ctx.Err()
}

func warmCPUAndToneMapCapabilities(ctx context.Context, ffmpegPath string) {
	if ctx.Err() != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = sdrFilters.get(ctx, ffmpegPath)
	}()
	go func() {
		defer wg.Done()
		_, _ = tonemap.Probe(ctx, ffmpegPath, "", "")
	}()
	wg.Wait()
}

// warmBackendCapabilities warms FFmpeg metadata listings concurrently with
// per-backend hardware capability probes and tonemap.Probe (which populates
// on-disk GPU shader/kernel caches). All auxiliary checks are best-effort and
// stop promptly when ctx is canceled.
func warmBackendCapabilities(ctx context.Context, ffmpegPath, backend, configuredHWDevice, preset string) {
	if ctx.Err() != nil {
		return
	}
	devices := hardwareEncoderWarmupDevices(backend, configuredHWDevice)

	// Run pure CPU-side FFmpeg metadata listings concurrently while the GPU
	// warms encoder/rate-control/tone-map probes sequentially.
	var listingsWG sync.WaitGroup
	runListing := func(fn func()) {
		listingsWG.Add(1)
		go func() {
			defer listingsWG.Done()
			if ctx.Err() != nil {
				return
			}
			fn()
		}()
	}
	runListing(func() { _ = sdrFilters.get(ctx, ffmpegPath) })
	switch backend {
	case transcodeHWQSV:
		runListing(func() { _ = sdrDecoders.get(ctx, ffmpegPath) })
		runListing(func() { _ = sdrQSVVPP.get(ctx, ffmpegPath) })
	case transcodeHWVAAPI:
		runListing(func() { _ = sdrDecoders.get(ctx, ffmpegPath) })
		for _, dev := range devices {
			if isAMDDRMDevice(dev) {
				runListing(func() { _ = supportsVulkanQueue(ctx, ffmpegPath) })
				break
			}
		}
	case transcodeHWVideoToolbox:
		runListing(func() { _ = sdrVTVBR.get(ctx, ffmpegPath) })
	}

	warmBackendGPUProbes(ctx, ffmpegPath, backend, configuredHWDevice, preset, devices)
	listingsWG.Wait()
}

func warmBackendGPUProbes(ctx context.Context, ffmpegPath, backend, configuredHWDevice, preset string, devices []string) {
	if ctx.Err() != nil {
		return
	}
	toneMapDevice := ToneMapProbeDevice(configuredHWDevice, backend)
	switch backend {
	case transcodeHWNVENC:
		dev := ""
		if len(devices) > 0 {
			dev = devices[0]
		}
		// Warm the active preset's optional features first, then remaining
		// NVENC features and HEVC so no preset/codec switch pays cold probes.
		if NormalizeTranscodePreset(preset) == TranscodePresetQuality {
			probeNVENCH264TF(ctx, ffmpegPath, dev)
			if ctx.Err() != nil {
				return
			}
			probeNVENCHEVCQualityTF(ctx, ffmpegPath, dev)
			if ctx.Err() != nil {
				return
			}
			probeNVENCHEVCSplitEncode(ctx, ffmpegPath, dev)
		} else {
			probeNVENCHEVCSplitEncode(ctx, ffmpegPath, dev)
			if ctx.Err() != nil {
				return
			}
			probeNVENCH264TF(ctx, ffmpegPath, dev)
			if ctx.Err() != nil {
				return
			}
			probeNVENCHEVCQualityTF(ctx, ffmpegPath, dev)
		}
		if ctx.Err() != nil {
			return
		}
		_ = probeHardwareHEVCEncoder(ctx, transcodeHWNVENC, ffmpegPath, dev, false)
		if ctx.Err() != nil {
			return
		}
		_, _ = tonemap.Probe(ctx, ffmpegPath, tonemap.BackendNVENC, toneMapDevice)

	case transcodeHWQSV:
		for _, dev := range devices {
			if ctx.Err() != nil {
				return
			}
			lpHEVC := probeIntelLowPower(ctx, ffmpegPath, transcodeHWQSV, transcodeCodecHEVC, dev, vaapiRateControlVBR)
			if ctx.Err() != nil {
				return
			}
			_ = probeIntelLowPower(ctx, ffmpegPath, transcodeHWQSV, transcodeCodecH264, dev, vaapiRateControlVBR)
			if ctx.Err() != nil {
				return
			}
			_ = probeHardwareHEVCEncoder(ctx, transcodeHWQSV, ffmpegPath, dev, false)
			if !lpHEVC && ctx.Err() == nil {
				_ = probeHardwareHEVCEncoder(ctx, transcodeHWQSV, ffmpegPath, dev, true)
			}
		}
		if ctx.Err() != nil {
			return
		}
		_, _ = tonemap.Probe(ctx, ffmpegPath, tonemap.BackendQSV, toneMapDevice)

	case transcodeHWVAAPI:
		for _, dev := range devices {
			if ctx.Err() != nil {
				return
			}
			_ = vaapiRateControlAvailable(ctx, ffmpegPath, dev, encoderH264VAAPI, vaapiRateControlVBR)
			if ctx.Err() != nil {
				return
			}
			_ = vaapiRateControlAvailable(ctx, ffmpegPath, dev, hevcVAAPIEncoderV3, vaapiRateControlVBR)
			if ctx.Err() != nil {
				return
			}
			if !isAMDDRMDevice(dev) {
				_ = probeQSVSupportsVME(ctx, ffmpegPath, dev)
				if ctx.Err() != nil {
					return
				}
				_ = probeIntelLowPower(ctx, ffmpegPath, transcodeHWVAAPI, transcodeCodecHEVC, dev, vaapiRateControlVBR)
				if ctx.Err() != nil {
					return
				}
				_ = probeIntelLowPower(ctx, ffmpegPath, transcodeHWVAAPI, transcodeCodecH264, dev, vaapiRateControlVBR)
			}
		}
		if ctx.Err() != nil {
			return
		}
		_, _ = tonemap.Probe(ctx, ffmpegPath, tonemap.BackendVAAPI, toneMapDevice)

	case transcodeHWVideoToolbox:
		_, _ = videoToolboxSupportsTargetCodecContext(ctx, ffmpegPath, transcodeCodecHEVC)
		if ctx.Err() != nil {
			return
		}
		_, _ = tonemap.Probe(ctx, ffmpegPath, tonemap.BackendVideoToolbox, "")
	}
}

func warmHardwareEncoderCached(
	ctx context.Context,
	ffmpegPath, backend, configuredHWDevice string,
	state *hardwareEncoderWarmupState,
	run hardwareEncoderWarmupRunner,
) error {
	if backend == "" || backend == HWAccelNone {
		return nil
	}
	devices := hardwareEncoderWarmupDevices(backend, configuredHWDevice)
	cacheKey := ffmpegIdentityKey(ffmpegPath) + "\x00" + backend + "\x00" + strings.Join(devices, ",")
	now := time.Now()
	state.Lock()
	entry, ok := state.entries[cacheKey]
	state.Unlock()
	if ok && (entry.err == nil || now.Before(entry.expiresAt)) {
		return entry.err
	}

	value, err, _ := state.group.Do(cacheKey, func() (any, error) {
		state.Lock()
		cached, found := state.entries[cacheKey]
		state.Unlock()
		if found && (cached.err == nil || time.Now().Before(cached.expiresAt)) {
			return nil, cached.err
		}
		// Once a caller starts the shared flight, its disconnect or shutdown race
		// must not poison the negative cache for other viewers. Each command keeps
		// its own short deadline below.
		warmErr := warmHardwareEncoderWithRunner(context.WithoutCancel(ctx), hardwareEncoderWarmupTimeout, ffmpegPath, backend, devices, run)
		fresh := hardwareEncoderWarmupCacheEntry{err: warmErr}
		if warmErr != nil {
			fresh.expiresAt = time.Now().Add(hardwareEncoderWarmupNegativeTTL)
		}
		state.Lock()
		state.entries[cacheKey] = fresh
		state.Unlock()
		return nil, warmErr
	})
	_ = value
	return err
}

func warmHardwareEncoderWithRunner(ctx context.Context, timeout time.Duration, ffmpegPath, backend string, devices []string, run hardwareEncoderWarmupRunner) error {
	if backend == "" || backend == HWAccelNone || run == nil {
		return nil
	}
	if len(devices) == 0 {
		devices = []string{""}
	}
	var result error
	for _, device := range devices {
		args := hardwareSmokeEncodeArgs(backend, device)
		if len(args) == 0 {
			continue
		}
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		if backend == transcodeHWQSV {
			// Wait for the shared command to exit before declaring warmup
			// complete. A driver that rejects VME may still work in default
			// mode with the time remaining on this device's deadline.
			entry := probeQSVEncoder(ctx, ffmpegPath, device, func(args ...string) ([]byte, error) {
				return run(attemptCtx, ffmpegPath, args...)
			})
			if entry.definite {
				cancel()
				continue
			}
			if err := attemptCtx.Err(); err != nil {
				cancel()
				result = errors.Join(result, err)
				continue
			}
		}
		output, err := run(attemptCtx, ffmpegPath, args...)
		cancel()
		if err != nil {
			result = errors.Join(result, fmt.Errorf("warm %s encoder on %q: %s", backend, device, FormatFFmpegProbeFailure(err, output)))
		}
	}
	return result
}

func runHardwareEncoderWarmup(ctx context.Context, ffmpegPath string, args ...string) ([]byte, error) {
	return procgroup.CommandContext(ctx, ffmpegPath, args...).CombinedOutput()
}

func hardwareEncoderWarmupDevices(backend, configured string) []string {
	if configuredDevices := ParseHWDeviceSet(configured).List(); len(configuredDevices) > 0 {
		if backend == transcodeHWNVENC {
			return []string{configuredDevices[0]}
		}
		return append([]string(nil), configuredDevices...)
	}
	if backend == transcodeHWNVENC {
		return []string{""}
	}
	renderDevices := listRenderDevices(defaultDRIDir)
	if backend == transcodeHWQSV {
		intelDevices := renderDevices[:0]
		for _, device := range renderDevices {
			if isIntelDevice(device) {
				intelDevices = append(intelDevices, device)
			}
		}
		if len(intelDevices) > 0 {
			return intelDevices
		}
	}
	if len(renderDevices) > 0 {
		return renderDevices
	}
	return []string{defaultRenderDevicePath}
}

// hardwareSmokeEncodeArgs builds the one-frame synthetic encode shared by
// encoder warmup and the auto-detection capability probes: the same
// initialization chain a real transcode uses, driven by testsrc2 so no media
// file is required.
func hardwareSmokeEncodeArgs(backend, device string) []string {
	base := []string{ffmpegHideBannerArg, ffmpegLogLevelArg, ffmpegErrorLogLevel}
	switch backend {
	case transcodeHWQSV:
		if strings.TrimSpace(device) == "" {
			device = defaultRenderDevicePath
		}
		base = append(base, tonemap.QSVInitDeviceArgs(device)...)
		base = append(base, "-filter_hw_device", "qs")
	case transcodeHWVAAPI:
		if strings.TrimSpace(device) == "" {
			device = defaultRenderDevicePath
		}
		base = append(base, tonemap.VAAPIInitDeviceArgs(vaapiHWDeviceAlias, device)...)
		base = append(base, "-filter_hw_device", vaapiHWDeviceAlias)
	case transcodeHWNVENC:
		// Even an unconfigured CUDA decoder selects device zero. Without
		// CUDA input frames NVENC could probe a different GPU.
		base = append(base, tonemap.CUDAInitDeviceArgs(nvencFilterDeviceAlias, device)...)
		base = append(base, "-filter_hw_device", nvencFilterDeviceAlias)
	default:
		return nil
	}
	base = append(base, "-f", "lavfi", "-i", smokeEncodeSource)
	switch backend {
	case transcodeHWQSV:
		base = append(base, "-vf", "format=nv12,hwupload=extra_hw_frames=64", "-frames:v", "1", "-an", "-c:v", "h264_qsv")
	case transcodeHWVAAPI:
		base = append(base, "-vf", "format=nv12,hwupload", "-frames:v", "1", "-an", "-c:v", "h264_vaapi")
	case transcodeHWNVENC:
		base = append(base, "-vf", "hwupload", "-frames:v", "1", "-an", "-c:v", encoderH264NVENC)
	}
	return append(base, "-f", "null", "-")
}
