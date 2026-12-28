package playback

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// VulkanQueueCandidate limits the extra frame of buffering to fresh local
// native UHD VAAPI streams, including films with cropped bars. Hardware
// and FFmpeg checks follow GPU allocation.
func (opts TranscodeOpts) VulkanQueueCandidate() bool {
	const integrated = "integrated"
	if !opts.FastStart || opts.ExecutionMode != integrated || opts.Reconstructed || opts.AvoidHWDevice != "" ||
		opts.SeekSeconds != 0 || opts.StreamOriginSeconds != 0 || opts.StartSegmentNumber != 0 ||
		opts.preparedFileEncode || opts.PreparedTracks != nil || opts.AudioOnly || audiobookHLS(opts) ||
		opts.SubtitleBurnIn || opts.SubtitleRendition {
		return false
	}
	if opts.ToneMapMode != tonemap.ModeHardware || !vaapiVulkanToneMap(opts) || opts.ToneMapPreflightRequired ||
		opts.SoftwareVideoDecode || opts.softwareEncode || !opts.SourceVideoProgressive || !sourceIsHEVCMain10(opts) ||
		opts.SourceVideoWidth != 3840 || opts.SourceVideoHeight < 1440 || opts.SourceVideoHeight > 2160 ||
		opts.SourceVideoHeight%2 != 0 || opts.TargetResolution != heightLabel(opts.SourceVideoHeight) ||
		opts.TargetBitrateKbps <= 0 || effectiveTargetVideoCodec(opts) != transcodeCodecHEVC {
		return false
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

// Probe the same executable spelling we pass to FFmpeg. A configured
// wrapper can change its target without changing its own file identity.
// Check each eligible launch, including the synchronous retry.
func supportsVulkanQueue(ctx context.Context, bin string) bool {
	if !filepath.IsAbs(bin) && filepath.Base(bin) != bin {
		// The encoder runs in its output directory, unlike the probe.
		return false
	}
	out, err := runFFmpegProbe(ctx, hwProbeCommandTimeout, bin, ffmpegFlagHideBanner, "-abort_on", "partial_hls", "-h", "filter=libplacebo")
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(out)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "silo_amd_queue" && fields[1] == "<boolean>" {
			return true
		}
	}
	return false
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
		failure.RetryUnsafe = ctx.Err() != nil || UnsafeStartupRetry(err)
		if !time.Now().Before(deadline) {
			failure.HardwareRetryUsed = true
		}
		if errors.Is(err, errStartupAudioPending) && !attempt.skipShortAudio && stage.Err() == nil && time.Now().Before(deadline) {
			attempt.skipShortAudio = true
			attempt.retryAudioRevision = session.audioSource().revision
		} else if failure.RetryUnsafe || failure.WasRunning || failure.HardwareRetryUsed {
			return nil, failure
		} else {
			attempt.vulkanQueue, attempt.vulkanQueueRetry = false, true
		}
		attempt.HWDevice = failure.FailedDevice
		session, err = startup.StartAttempt(stage, attempt)
		if err != nil {
			// Spawn failures retain their own retry classification.
			return nil, err
		}
	}
}

// The generation wait checks the final exit. Confirm this new fMP4
// playlist also starts with the segment the player will request.
func (s *TranscodeSession) waitVulkanMedia(ctx context.Context, deadline time.Time) error {
	manifest, err := s.waitForStartupManifest(ctx, deadline)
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
	if !isFiniteV3(first) || first <= 0 || len(files) != 2 || files[0] != hlsInitSegmentName ||
		files[1] != segmentFilename(0, s.opts) || (!s.running && !startupFilesReady(manifest, s.outputDir, 1)) {
		return ErrTranscodeFailed
	}
	return nil
}
