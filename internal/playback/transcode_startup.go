package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// TranscodeStartFunc launches one FFmpeg attempt. StartTranscode is the
// production implementation; callers substitute their own seams.
type TranscodeStartFunc func(context.Context, TranscodeOpts) (*TranscodeSession, error)

// TranscodeStartupRetry selects the single legacy retry a startup takes when
// its automatic pipeline is not enabled and FFmpeg exits before its first
// manifest. An enabled pipeline never takes it: its last stage is software.
// When the hardware decoder rejected the source, every policy except
// TranscodeStartupRetryNone walks NewSoftwareDecodeRetryPipeline instead.
type TranscodeStartupRetry uint8

const (
	// TranscodeStartupRetryNone fails on the first early exit.
	TranscodeStartupRetryNone TranscodeStartupRetry = iota
	// TranscodeStartupRetryOtherDevice retries one clean generation on the
	// acceleration StartupRetryHWAccel returns, preferring another configured
	// render device. It is the native local transport's policy.
	TranscodeStartupRetryOtherDevice
	// TranscodeStartupRetryAccelChange retries only when StartupRetryHWAccel
	// changes the acceleration (VideoToolbox to software). It is the transcode
	// node's policy.
	TranscodeStartupRetryAccelChange
)

// TranscodeStartup configures StartReadyTranscode and StartReconstructTranscode.
type TranscodeStartup struct {
	// Timeout bounds each attempt's wait for its first manifest. Zero uses
	// ManifestStartupTimeout.
	Timeout time.Duration
	// Start launches one attempt. Nil uses StartTranscode.
	Start TranscodeStartFunc
	// LegacyRetry applies only when the pipeline is not enabled.
	LegacyRetry TranscodeStartupRetry
}

// TranscodeStartupError reports a startup whose FFmpeg process never produced
// its first manifest. A StartTranscode error is returned unchanged instead, so
// errors.As distinguishes a readiness failure from a spawn failure.
type TranscodeStartupError struct {
	// Err is the final attempt's readiness error.
	Err error
	// WasRunning is true when the final attempt was still running at the
	// deadline (fresh start only; the process has been closed).
	WasRunning bool
	// FailedDevice is the concrete device the final attempt ran on.
	FailedDevice string
}

func (e *TranscodeStartupError) Error() string {
	return fmt.Sprintf("transcode did not become ready: %v", e.Err)
}

func (e *TranscodeStartupError) Unwrap() error { return e.Err }

// StartReadyTranscode starts FFmpeg for a fresh generation and returns only
// after its first playable manifest. When FFmpeg exits before that manifest,
// an enabled pipeline moves to its next safer path, and a disabled one takes
// startup.LegacyRetry. A process still running at the deadline is closed and
// the start fails; it is never duplicated by a second encoder. Every failed
// attempt is closed, output directory included.
func StartReadyTranscode(ctx context.Context, pipeline *AutoTranscodePipeline, startup TranscodeStartup) (*TranscodeSession, error) {
	return runTranscodeStartup(ctx, pipeline, startup, false)
}

// StartReconstructTranscode rebuilds a lost generation in its existing output
// directory. It differs from StartReadyTranscode in three ways:
//   - With no fallback available (a disabled pipeline whose legacy retry does
//     not apply) it starts once and returns without waiting, because segment
//     requests already wait for a reconstructed process. A start that decodes
//     on the GPU under an explicit hardware backend is the exception; see
//     startReconstructOnce.
//   - A process still running at the deadline is kept and returned.
//   - A failed attempt followed by another is stopped with CloseProcess,
//     keeping segments the client may still request; only the final failure
//     closes the session and its directory.
func StartReconstructTranscode(ctx context.Context, pipeline *AutoTranscodePipeline, startup TranscodeStartup) (*TranscodeSession, error) {
	if !pipeline.Enabled() {
		if _, retryable := legacyStartupRetry(startup.LegacyRetry, pipeline.Current(), ""); !retryable {
			return startReconstructOnce(ctx, pipeline.Current(), startup)
		}
	}
	return runTranscodeStartup(ctx, pipeline, startup, true)
}

// startReconstructOnce starts a reconstruct that has no fallback order. Its
// recipe card may have been minted where the GPU decodes this source: on
// another node, or before the operator chose this backend. So a start that is
// HardwareDecodeRetryEligible is watched until its first manifest or its exit,
// and a decoder rejection walks NewSoftwareDecodeRetryPipeline in the same
// output directory. A ready, slow or otherwise failed process is returned as
// started, for the segment path to serve or recover.
func startReconstructOnce(ctx context.Context, opts TranscodeOpts, startup TranscodeStartup) (*TranscodeSession, error) {
	session, err := startup.start(ctx, opts)
	if err != nil || !HardwareDecodeRetryEligible(opts) {
		return session, err
	}
	// A reconstruct serves every request waiting on it, so neither this wait
	// nor the retry may end with the request that triggered it.
	detached := context.WithoutCancel(ctx)
	_, waitErr := session.WaitForGenerationManifestContext(detached, startup.timeout())
	decodeRetry := NewSoftwareDecodeRetryPipeline(opts, waitErr)
	if !decodeRetry.Enabled() {
		return session, nil
	}
	slog.WarnContext(ctx, "hardware decoder rejected the source during reconstruct; retrying with CPU decoding",
		"component", "playback",
		"playback_session_id", opts.LogSessionID(),
		"failed_device", session.Opts().HWDevice,
		"error", waitErr,
	)
	// The retry writes into this directory.
	_ = session.CloseProcess()
	return runTranscodeStartup(detached, decodeRetry, startup, true)
}

func (startup TranscodeStartup) start(ctx context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
	if startup.Start == nil {
		return StartTranscode(ctx, opts)
	}
	return startup.Start(ctx, opts)
}

func (startup TranscodeStartup) timeout() time.Duration {
	if startup.Timeout <= 0 {
		return ManifestStartupTimeout
	}
	return startup.Timeout
}

// runTranscodeStartup starts attempts until one produces a manifest. See
// StartReconstructTranscode for the reconstruct rules.
func runTranscodeStartup(ctx context.Context, pipeline *AutoTranscodePipeline, startup TranscodeStartup, reconstruct bool) (*TranscodeSession, error) {
	// A fresh start stops waiting when its request ends: the caller holds the
	// session lifecycle lock for the whole wait and discards the transport once
	// its request is gone, so waiting on only delays the client's retry. A
	// reconstruct serves every segment request waiting on it, so each attempt's
	// launch and wait outlive the one that triggered it. StartTranscode returns
	// a canceled context's error for some recipes (an HEVC target, a capped
	// VAAPI encode, burned-in text subtitles), which would fail the rebuild
	// for all of them.
	attemptCtx := ctx
	if reconstruct {
		attemptCtx = context.WithoutCancel(ctx)
	}
	attempt := pipeline.Current()
	legacyRetryUsed := false
	for {
		session, err := startup.start(attemptCtx, attempt)
		if err != nil {
			// Validation, directory, and exec failures are not hardware
			// failures; another path cannot fix them.
			return nil, err
		}

		_, err = session.WaitForGenerationManifestContext(attemptCtx, startup.timeout())
		if err == nil {
			pipeline.RememberSuccess()
			return session, nil
		}
		if attemptCtx.Err() != nil {
			// A fresh start's requester left (a reconstruct's context never
			// ends); this says nothing about the device, so the pipeline
			// neither advances nor remembers a result.
			wasRunning := session.IsRunning()
			failedDevice := session.Opts().HWDevice
			_ = session.Close()
			return nil, &TranscodeStartupError{Err: err, WasRunning: wasRunning, FailedDevice: failedDevice}
		}

		wasRunning := session.IsRunning()
		if wasRunning && reconstruct {
			slog.WarnContext(ctx, "reconstructed transcode slow to produce a manifest",
				"component", "playback",
				"playback_session_id", attempt.LogSessionID(),
				"error", err,
			)
			return session, nil
		}

		failedDevice := session.Opts().HWDevice
		next := false
		if !wasRunning {
			if pipeline.RetryOnCPUComposite(err) || pipeline.AdvanceAfterFailure(failedDevice) {
				attempt = pipeline.Current()
				next = true
			} else if decodeRetry := legacyDecodeRetryPipeline(startup.LegacyRetry, pipeline, legacyRetryUsed, attempt, err); decodeRetry.Enabled() {
				// The decoder rejected the source, so repeating the GPU
				// decode fails again. Walk CPU decode instead, as auto would.
				pipeline = decodeRetry
				attempt = pipeline.Current()
				legacyRetryUsed = true
				next = true
			} else if !pipeline.Enabled() && !legacyRetryUsed {
				attempt, next = legacyStartupRetry(startup.LegacyRetry, attempt, failedDevice)
				legacyRetryUsed = next
			}
		}
		if reconstruct && next {
			// The next attempt writes into this directory.
			_ = session.CloseProcess()
		} else {
			_ = session.Close()
		}
		if !next {
			return nil, &TranscodeStartupError{Err: err, WasRunning: wasRunning, FailedDevice: failedDevice}
		}

		slog.WarnContext(ctx, "transcode exited during startup; trying a safer path",
			"component", "playback",
			"playback_session_id", attempt.LogSessionID(),
			"failed_device", failedDevice,
			"next_hw_accel", attempt.HWAccel,
			"next_software_decode", attempt.SoftwareVideoDecode,
			"error", err,
		)
	}
}

// hardwareDecodeUnsupportedMarkers are FFmpeg startup errors that mean the
// GPU's decoder cannot take this source at all, so running the same command
// again fails the same way.
//   - NVDEC prints the first when the card has no decoder for the codec,
//     profile or bit depth (HEVC on a Maxwell GM204, for example) even though
//     NVENC encodes fine.
//   - The second is ffmpegAV1HardwareDecodeUnavailable.
//   - FFmpeg prints the third when it decoded the source on the CPU because no
//     hardware decoder took it, and the graph that expects hardware frames
//     cannot accept system-memory ones. On a GPU-decoded start that is how a
//     QSV or VAAPI start fails for a codec or profile the GPU lacks.
//
// The generic "Failed setup for format" line is left out: FFmpeg prints it
// when other hardware setup fails too, and goes on to decode in
// software where the codec has a software decoder.
var hardwareDecodeUnsupportedMarkers = []string{
	"Hardware is lacking required capabilities",
	ffmpegAV1HardwareDecodeUnavailable,
	ffmpegFormatNegotiationFailure,
}

// ffmpegFormatNegotiationFailure is the line FFmpeg prints when two linked
// filters share no pixel format, colorspace or range it can convert between.
const ffmpegFormatNegotiationFailure = "Impossible to convert between the formats supported by the filter"

// ffmpegAV1HardwareDecodeUnavailable is the line FFmpeg's native AV1 decoder
// prints when the GPU has no AV1 decoder (an Intel Coffee Lake UHD 630, for
// example). That decoder has no software path, so it rejects every packet,
// and FFmpeg reads on to the end of the input before it exits. On a large
// file that outlasts the startup wait, so the process is stopped as soon as
// the line appears (see ffmpegStderrWriter) and the exit is classified like
// any other decoder rejection.
const ffmpegAV1HardwareDecodeUnavailable = "doesn't support hardware accelerated AV1 decoding"

// ffmpegAV1DecoderLogPrefix starts every line the native AV1 decoder logs,
// such as "[av1 @ 0x5581c2a0] Your platform doesn't support ...".
const ffmpegAV1DecoderLogPrefix = "[av1 @ "

// ErrHardwareDecodeUnsupported marks an FFmpeg failure whose diagnostics say
// the hardware decoder cannot decode the source. errors.Is finds it on the
// startup errors TranscodeSession and PrepareFile return.
var ErrHardwareDecodeUnsupported = errors.New("hardware decoder cannot decode the source")

// IsHardwareDecodeUnsupported reports whether a startup error says the
// hardware decoder cannot decode this source.
func IsHardwareDecodeUnsupported(err error) bool {
	return errors.Is(err, ErrHardwareDecodeUnsupported)
}

// classifyFFmpegFailure marks err with ErrHardwareDecodeUnsupported when
// stderr carries a decoder rejection, leaving its message unchanged. Callers
// pass FFmpeg's whole retained stderr, not the excerpt an error message keeps,
// so earlier output cannot push the rejection out of view.
func classifyFFmpegFailure(err error, stderr string) error {
	if err == nil {
		return nil
	}
	for _, marker := range hardwareDecodeUnsupportedMarkers {
		if strings.Contains(stderr, marker) {
			return &hardwareDecodeUnsupportedError{err: err}
		}
	}
	return err
}

// ErrGPUCompositeFailed marks an FFmpeg failure of a generation that
// composited bitmap subtitles on the GPU with overlay_cuda and could not
// configure its filter graph. errors.Is finds it on the same errors as
// ErrHardwareDecodeUnsupported; NewSoftwareDecodeRetryPipeline answers it
// first.
var ErrGPUCompositeFailed = errors.New("GPU subtitle composite failed")

// ffmpegSimpleFilterInitFailure is the line FFmpeg prints when a -vf graph
// cannot be initialized.
const ffmpegSimpleFilterInitFailure = "Error initializing a simple filtergraph"

// ffmpegFilterRuntimeFailure is the line FFmpeg prints when a filter fails
// while processing frames after graph setup succeeded.
const ffmpegFilterRuntimeFailure = "Error while filtering"

// gpuTextSubtitleRuntimeErrorMarkers identify diagnostics emitted by Silo
// FFmpeg's GPU text-subtitle filters (silo_subtitles_cuda, silo_subtitles_vt)
// during setup or per-frame rendering (Metal texture wrapping, Metal command
// buffer failures, unsupported surface formats, or subtitle safety limits).
var gpuTextSubtitleRuntimeErrorMarkers = []string{
	"silo_subtitles_vt Metal command buffer failed",
	"CVMetalTextureCacheCreateTextureFromImage failed",
	"Failed to create CVMetalTextureCache",
	"Failed to load silo_subtitles_vt Metal library",
	"Failed to build silo_sub_blend_tiles_",
	"silo_subtitles_vt requires VideoToolbox hardware frames",
	"Unsupported VideoToolbox sw_format",
	"silo_subtitles_cuda requires",
	"Unsupported CUDA sw format for silo_subtitles_cuda",
	"Subtitle rect count exceeds safety limit",
	"Subtitle alpha atlas exceeds safety limit",
	"Subtitle tile index count exceeds safety limit",
}

// gpuCompositeFailure reports whether a generation that ran with opts
// composited subtitles on the GPU (overlay_cuda, silo_subtitles_cuda, or
// silo_subtitles_vt) and its stderr shows a GPU subtitle setup or frame
// processing failure. The one-frame probe cannot prove every source's graph or
// subtitle track, so this is how a real failure falls back to CPU compositing.
func gpuCompositeFailure(opts TranscodeOpts, stderr string) bool {
	if nvencGPUOverlayActive(opts) {
		return strings.Contains(stderr, ffmpegFilterSetupFailure) ||
			strings.Contains(stderr, ffmpegFormatNegotiationFailure)
	}
	if !gpuTextSubtitleActive(opts) {
		return false
	}
	for _, marker := range gpuTextSubtitleRuntimeErrorMarkers {
		if strings.Contains(stderr, marker) {
			return true
		}
	}
	activeFilter := siloSubtitlesCUDAFilterName
	if vtGPUTextSubtitleActive(opts) {
		activeFilter = siloSubtitlesVTFilterName
	}
	hasFilterFailure := strings.Contains(stderr, ffmpegFilterSetupFailure) ||
		strings.Contains(stderr, ffmpegFormatNegotiationFailure) ||
		strings.Contains(stderr, ffmpegSimpleFilterInitFailure) ||
		strings.Contains(stderr, ffmpegFilterRuntimeFailure)
	return hasFilterFailure && stderrMentionsFilterError(stderr, activeFilter)
}

// stderrMentionsFilterError reports whether stderr carries a non-warning line
// naming filterName (such as a "[Parsed_silo_subtitles_vt_...]" error),
// ignoring benign decode warnings that could precede an unrelated later crash.
func stderrMentionsFilterError(stderr, filterName string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, filterName) && !strings.Contains(line, "Subtitle decode error (ignored)") {
			return true
		}
	}
	return false
}

// classifyGenerationFailure classifies an FFmpeg failure like
// classifyFFmpegFailure and also marks it with ErrGPUCompositeFailed when the
// generation that ran with opts failed its GPU subtitle composite.
func classifyGenerationFailure(err error, opts TranscodeOpts, stderr string) error {
	err = classifyFFmpegFailure(err, stderr)
	if err != nil && gpuCompositeFailure(opts, stderr) {
		return &gpuCompositeFailedError{err: err}
	}
	return err
}

type gpuCompositeFailedError struct{ err error }

func (e *gpuCompositeFailedError) Error() string { return e.err.Error() }

func (e *gpuCompositeFailedError) Unwrap() error { return e.err }

func (e *gpuCompositeFailedError) Is(target error) bool {
	return target == ErrGPUCompositeFailed
}

type hardwareDecodeUnsupportedError struct{ err error }

func (e *hardwareDecodeUnsupportedError) Error() string { return e.err.Error() }

func (e *hardwareDecodeUnsupportedError) Unwrap() error { return e.err }

func (e *hardwareDecodeUnsupportedError) Is(target error) bool {
	return target == ErrHardwareDecodeUnsupported
}

// NewSoftwareDecodeRetryPipeline returns the fallback for a startup whose
// hardware decoder rejected the source (see IsHardwareDecodeUnsupported): CPU
// decode with the configured hardware encoder, then CPU decode and encode.
// It is the same order hw_accel=auto walks after its first stage, so an
// explicit acceleration keeps its GPU encoder when the upload works and still
// reaches software when it does not. The pipeline keeps its own cache, so an
// explicit setting never changes what hw_accel=auto prefers.
//
// A failed GPU subtitle composite (ErrGPUCompositeFailed) is answered first:
// the same GPU decode and encoder with the subtitle composited on the CPU, then
// the order above when the attempt was HardwareDecodeRetryEligible. A
// tone-mapped attempt gets only the first stage, because its graph names its
// executor.
//
// The returned pipeline is disabled (Enabled reports false) when the cause is
// any other failure or the attempt was not HardwareDecodeRetryEligible.
func NewSoftwareDecodeRetryPipeline(failed TranscodeOpts, cause error) *AutoTranscodePipeline {
	if errors.Is(cause, ErrGPUCompositeFailed) && !failed.gpuCompositeFailed {
		retry := failed
		retry.gpuCompositeFailed = true
		pipeline := &AutoTranscodePipeline{base: retry, cache: newAutoTranscodePipelineCache(), enabled: true}
		pipeline.stages = []autoTranscodeStage{autoTranscodeFullHardware}
		if HardwareDecodeRetryEligible(failed) {
			pipeline.stages = append(pipeline.stages, autoTranscodeMixed, autoTranscodeSoftware)
		}
		pipeline.cacheKey = autoTranscodePipelineCacheKey(retry)
		return pipeline
	}
	if !IsHardwareDecodeUnsupported(cause) || !HardwareDecodeRetryEligible(failed) {
		return &AutoTranscodePipeline{base: failed}
	}
	retry := failed
	retry.SoftwareVideoDecode = true
	return newResolvedAutoTranscodePipeline(retry, newAutoTranscodePipelineCache())
}

// HardwareDecodeRetryEligible reports whether a start with opts could take the
// CPU-decode retry after a decoder rejection: a video transcode on a hardware
// backend that decodes on the GPU and carries no tone-map recipe (whose filter
// graph names its executor). A start that would not otherwise wait for its
// first manifest uses it to decide whether a rejection is worth waiting for.
// It reads only the options, so a backend that a probe later turns into
// software still counts.
func HardwareDecodeRetryEligible(opts TranscodeOpts) bool {
	return !resolveSoftwareVideoDecode(opts).SoftwareVideoDecode &&
		!IsMPEG4Part2VideoCodec(opts.SourceVideoCodec) &&
		opts.ToneMapMode == "" &&
		!strings.EqualFold(opts.TargetCodecVideo, "copy") &&
		isHardwareTranscodeBackend(opts.HWAccel)
}

// legacyDecodeRetryPipeline returns the CPU-decode fallback a startup outside
// the automatic pipeline takes in place of its legacy retry, or a disabled
// pipeline when policy allows no retry, the retry was taken, or cause is not a
// hardware decoder rejection.
func legacyDecodeRetryPipeline(policy TranscodeStartupRetry, pipeline *AutoTranscodePipeline, legacyRetryUsed bool, failed TranscodeOpts, cause error) *AutoTranscodePipeline {
	if policy == TranscodeStartupRetryNone || pipeline.Enabled() || legacyRetryUsed {
		return &AutoTranscodePipeline{base: failed}
	}
	return NewSoftwareDecodeRetryPipeline(failed, cause)
}

// legacyStartupRetry returns the single retry main takes outside the
// automatic pipeline, and whether policy allows one for failed.
func legacyStartupRetry(policy TranscodeStartupRetry, failed TranscodeOpts, failedDevice string) (TranscodeOpts, bool) {
	retry := failed
	switch policy {
	case TranscodeStartupRetryOtherDevice:
		retry.HWAccel = StartupRetryHWAccel(failed)
		retry.AvoidHWDevice = failedDevice
		return retry, true
	case TranscodeStartupRetryAccelChange:
		retryAccel := StartupRetryHWAccel(failed)
		if retryAccel == failed.HWAccel {
			return failed, false
		}
		retry.HWAccel = retryAccel
		return retry, true
	default:
		return failed, false
	}
}
