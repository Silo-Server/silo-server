package playback

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// VulkanQueueCandidate limits the extra frame of buffering to fresh local
// 4K VAAPI-Vulkan streams (native UHD or downscaled to >=1080p, HEVC or H.264),
// including films with cropped bars. Hardware and FFmpeg checks follow GPU
// allocation.
func (opts TranscodeOpts) VulkanQueueCandidate() bool {
	const integrated = "integrated"
	if !opts.FastStart || opts.ExecutionMode != integrated || opts.Reconstructed || opts.AvoidHWDevice != "" ||
		opts.SeekSeconds != 0 || opts.StreamOriginSeconds != 0 || opts.StartSegmentNumber != 0 ||
		opts.preparedFileEncode || opts.PreparedTracks != nil || opts.AudioOnly || audiobookHLS(opts) ||
		opts.SubtitleBurnIn || opts.SubtitleRendition {
		return false
	}
	codec := effectiveTargetVideoCodec(opts)
	if codec != transcodeCodecHEVC && codec != transcodeCodecH264 {
		return false
	}
	if opts.ToneMapMode != tonemap.ModeHardware || !vaapiVulkanToneMap(opts) || opts.ToneMapPreflightRequired ||
		opts.SoftwareVideoDecode || opts.softwareEncode || !opts.SourceVideoProgressive || !sourceIsHEVCMain10(opts) ||
		opts.SourceVideoWidth != 3840 || opts.SourceVideoHeight < 1440 || opts.SourceVideoHeight > 2160 ||
		opts.SourceVideoHeight%2 != 0 || opts.TargetBitrateKbps <= 0 {
		return false
	}
	if opts.TargetResolution != heightLabel(opts.SourceVideoHeight) {
		targetHeight, ok := scaleTargetHeight(opts.TargetResolution)
		if !ok || targetHeight < 1080 || targetHeight > opts.SourceVideoHeight {
			return false
		}
	}
	// Preserve the ordinary retry on a different GPU when configured.
	return opts.vulkanQueueSource() && !ParseHWDeviceSet(opts.HWDevice).Multi()
}

func (opts TranscodeOpts) vulkanQueueSource() bool {
	switch opts.ToneMapSourceKind {
	case tonemap.SourcePQ, tonemap.SourceHLG:
		return !opts.ToneMapDVConfigPresent
	case tonemap.SourceDolbyVision:
		// ResolveSource requires preflight for every non-profile-5 RPU recipe.
		return opts.ToneMapDVConfigPresent && opts.ToneMapDVBLCompatIDPresent && opts.ToneMapDVBLPresent && opts.ToneMapDVRPUPresent
	}
	return false
}

type vulkanQueueCacheEntry struct {
	supported bool
	expiresAt time.Time
}

var vulkanQueueCache = struct {
	mu      sync.Mutex
	entries map[string]vulkanQueueCacheEntry
	group   singleflight.Group
}{entries: make(map[string]vulkanQueueCacheEntry)}

func invalidateVulkanQueueCache() {
	vulkanQueueCache.mu.Lock()
	clear(vulkanQueueCache.entries)
	vulkanQueueCache.mu.Unlock()
}

// vulkanQueueCacheKey binds the cached libplacebo queue capability to the
// hardware probe generation, the exact executable spelling, its resolved
// target path (catching symlink retargeting), size, mtime, and inode/ctime.
func vulkanQueueCacheKey(gen uint64, bin string) string {
	identityPath := bin
	if !strings.ContainsRune(identityPath, os.PathSeparator) {
		if resolved, err := exec.LookPath(identityPath); err == nil {
			identityPath = resolved
		}
	}
	if abs, err := filepath.Abs(identityPath); err == nil {
		identityPath = abs
	}
	if eval, err := filepath.EvalSymlinks(identityPath); err == nil {
		identityPath = eval
	}
	statIdentity := ffmpegIdentityKey(identityPath)
	inodeKey := ""
	if info, err := os.Stat(identityPath); err == nil {
		inodeKey = tonemap.FileStatKey(info)
	}
	return strings.Join([]string{
		strconv.FormatUint(gen, 10),
		bin,
		identityPath,
		statIdentity,
		inodeKey,
	}, "\x00")
}

// supportsVulkanQueue checks whether bin accepts -abort_on partial_hls and
// exposes libplacebo's silo_amd_queue boolean option. Results are coalesced
// with singleflight and cached per (hwProbeGeneration, binary identity) until
// InvalidateHWProbeCache or executable replacement.
func supportsVulkanQueue(ctx context.Context, bin string) bool {
	if !filepath.IsAbs(bin) && filepath.Base(bin) != bin {
		// The encoder runs in its output directory, unlike the probe.
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	gen := hwProbeGeneration()
	key := vulkanQueueCacheKey(gen, bin)
	now := hwProbeNow
	vulkanQueueCache.mu.Lock()
	if entry, ok := vulkanQueueCache.entries[key]; ok && (entry.expiresAt.IsZero() || now().Before(entry.expiresAt)) {
		vulkanQueueCache.mu.Unlock()
		return entry.supported
	}
	vulkanQueueCache.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}

	timeout, ttl := hwProbeCommandTimeout, hwProbeNegativeTTL
	ch := vulkanQueueCache.group.DoChan(key, func() (any, error) {
		vulkanQueueCache.mu.Lock()
		if entry, ok := vulkanQueueCache.entries[key]; ok && (entry.expiresAt.IsZero() || now().Before(entry.expiresAt)) {
			vulkanQueueCache.mu.Unlock()
			return entry, nil
		}
		vulkanQueueCache.mu.Unlock()

		out, err := runFFmpegProbe(context.Background(), timeout, bin, ffmpegFlagHideBanner, "-abort_on", "partial_hls", "-h", "filter=libplacebo")
		var entry vulkanQueueCacheEntry
		if err == nil {
			tonemap.ObserveLibplaceboHelp(out)
			entry.supported = parseVulkanQueueSupport(out)
		} else if !isUnsupportedPartialHLSOutput(out) {
			entry.expiresAt = now().Add(ttl)
		}
		if hwProbeGeneration() == gen {
			vulkanQueueCache.mu.Lock()
			if hwProbeGeneration() == gen {
				vulkanQueueCache.entries[key] = entry
			}
			vulkanQueueCache.mu.Unlock()
		}
		return entry, nil
	})
	select {
	case res := <-ch:
		entry, _ := res.Val.(vulkanQueueCacheEntry)
		return entry.supported
	case <-ctx.Done():
		return false
	}
}

func parseVulkanQueueSupport(out []byte) bool {
	for line := range strings.Lines(string(out)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "silo_amd_queue" && fields[1] == "<boolean>" {
			return true
		}
	}
	return false
}

func isUnsupportedPartialHLSOutput(out []byte) bool {
	text := string(out)
	return strings.Contains(text, "Failed to set value 'partial_hls' for option 'abort_on'") ||
		strings.Contains(text, "Error setting option abort_on")
}

func (opts *TranscodeOpts) resolveVulkanQueue(ctx context.Context, bin string) {
	if opts.vulkanQueueRetry {
		opts.vulkanQueueRetry = supportsVulkanQueue(ctx, bin)
		return
	}
	opts.vulkanQueue = opts.VulkanQueueCandidate() && opts.vaapiRateControl == vaapiRateControlVBR &&
		tonemap.IsRadeon780M(opts.HWDevice) && supportsVulkanQueue(ctx, bin)
}

// waitVulkan is entered only after the selected device and binary have
// confirmed the queue. Both launches use the same hardware deadline. A
// failed retry may still leave the native caller a software tone map.
func (startup TranscodeStartup) waitVulkan(ctx context.Context, session *TranscodeSession, attempt TranscodeOpts, deadline time.Time) (*TranscodeSession, error) {
	if deadline.IsZero() {
		deadline = time.Now().Add(startup.timeout())
	}
	stage, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		err := session.waitVulkanMedia(stage, deadline)
		if err == nil {
			err = stage.Err()
		}
		if err == nil && !time.Now().Before(deadline) {
			err = context.DeadlineExceeded
		}
		if err == nil {
			return session, nil
		}
		failure := &TranscodeStartupError{
			Err: err, WasRunning: session.IsRunning(), FailedDevice: session.Opts().HWDevice,
			HardwareRetryUsed: attempt.vulkanQueueRetry,
		}
		if closeErr := session.Close(); closeErr != nil {
			failure.Err, failure.RetryUnsafe = closeErr, true
			return nil, failure
		}
		// Spending the hardware deadline rules out another hardware start.
		// The caller can still fall back to a software tone map, as it does
		// for the ordinary renderer.
		failure.RetryUnsafe = ctx.Err() != nil
		if !time.Now().Before(deadline) {
			failure.HardwareRetryUsed = true
		}
		if failure.RetryUnsafe || failure.WasRunning || failure.HardwareRetryUsed {
			return nil, failure
		}
		attempt.HWDevice = failure.FailedDevice
		attempt.vulkanQueue, attempt.vulkanQueueRetry = false, true
		session, err = startup.start(stage, attempt)
		if err != nil {
			// Spawn failures retain their own retry classification.
			return nil, err
		}
	}
}

// The generation wait checks the final exit. Confirm this new playlist also
// starts with the segment (and fMP4 init segment, when applicable) the player
// will request.
func (s *TranscodeSession) waitVulkanMedia(ctx context.Context, deadline time.Time) error {
	manifest, err := s.WaitForGenerationManifestContext(ctx, max(0, time.Until(deadline)))
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waitErr != nil {
		return fmt.Errorf("%w: %w", ErrTranscodeFailed, s.waitErr)
	}
	timeline, err := parseManifestTimeline(manifest)
	if err != nil || len(timeline.entries) == 0 || timeline.mediaSequence != 0 {
		return ErrTranscodeFailed
	}
	first := timeline.entries[0].duration
	files, _ := manifestStartupFiles(manifest, 1)
	if !isFiniteV3(first) || first <= 0 || !vulkanStartupFilesMatch(s.opts, files) ||
		(!s.running && !startupFilesReady(manifest, s.outputDir, 1)) {
		return ErrTranscodeFailed
	}
	return nil
}

func vulkanStartupFilesMatch(opts TranscodeOpts, files []string) bool {
	wantSeg := segmentFilename(0, opts)
	if videoUsesFMP4(opts) {
		if len(files) != 2 {
			return false
		}
		return files[0] == hlsInitSegmentName && files[1] == wantSeg
	}
	return len(files) == 1 && files[0] == wantSeg
}
