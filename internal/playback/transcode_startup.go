package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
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
	// Timeout bounds each execution stage's wait for a manifest. Zero uses
	// ManifestStartupTimeout.
	Timeout time.Duration
	// StageDeadline continues an existing manifest wait when the caller
	// handled the first attempt. Later decode stages get a full Timeout.
	StageDeadline time.Time
	// Start launches one attempt. Nil uses StartTranscode.
	Start TranscodeStartFunc
	// LegacyRetry applies only when the pipeline is not enabled.
	LegacyRetry TranscodeStartupRetry
}

// TranscodeStartupError reports a startup whose FFmpeg process never produced
// its first manifest. Ordinary spawn errors are returned unchanged. A
// changed input during an audio retry rules out further fallback.
type TranscodeStartupError struct {
	// Err is the final attempt's readiness error.
	Err error
	// WasRunning is true when the final attempt was still running at the
	// deadline (fresh start only; the process has been closed).
	WasRunning bool
	// FailedDevice is the concrete device the final attempt ran on.
	FailedDevice string
	// HardwareRetryUsed prevents a caller from repeating a hardware stage
	// that already ran its fallback. A separate software stage may remain.
	HardwareRetryUsed bool
	// RetryUnsafe means cleanup failed, the request budget expired, or
	// another attempt could play a different movie.
	RetryUnsafe bool
}

func (e *TranscodeStartupError) Error() string {
	return fmt.Sprintf("transcode did not become ready: %v", e.Err)
}

func (e *TranscodeStartupError) Unwrap() error { return e.Err }

// UnsafeStartupRetry reports whether a caller must stop trying other recipes.
func UnsafeStartupRetry(err error) bool {
	failure, ok := errors.AsType[*TranscodeStartupError](err)
	return ok && failure.RetryUnsafe
}

func startupSourceUnverified(err error) bool {
	return errors.Is(err, errAudioSourceChanged) || errors.Is(err, errAudioSourceUnavailable) ||
		errors.Is(err, tonemap.ErrSourceRevisionChanged)
}

// StartReadyTranscode starts FFmpeg for a fresh generation and returns only
// after its first playable manifest. When FFmpeg exits before that manifest,
// an enabled pipeline moves to its next safer path, and a disabled one takes
// startup.LegacyRetry. A process still running at the deadline is closed and
// the start fails; it is never duplicated by a second encoder. Every failed
// attempt is closed, output directory included.
func StartReadyTranscode(ctx context.Context, pipeline *AutoTranscodePipeline, startup TranscodeStartup) (*TranscodeSession, error) {
	session, err := runTranscodeStartup(ctx, pipeline, startup, false)
	// Never leave provisional GPU options behind after a failed spawn,
	// timeout or cancellation. Callers can still inspect Current.
	if pipeline != nil && pipeline.confirmHigh10 != nil {
		if err != nil || session.Opts().SoftwareVideoDecode {
			pipeline.useHigh10SoftwareDecode()
		} else {
			pipeline.confirmHigh10 = nil
			pipeline.base.high10ProbeKey = ""
		}
	}
	return session, err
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
	opts = opts.WithStartupSource()
	session, err := startup.StartAttempt(ctx, opts)
	if err != nil || !HardwareDecodeRetryEligible(opts) {
		return session, err
	}
	// A reconstruct serves every request waiting on it, so neither this wait
	// nor the retry may end with the request that triggered it.
	detached := context.WithoutCancel(ctx)
	deadline := time.Now().Add(startup.timeout())
	_, waitErr := session.WaitForGenerationManifestContext(detached, startup.timeout())
	if UnsafeStartupRetry(waitErr) {
		_ = session.CloseProcess()
		return nil, waitErr
	}
	decodeRetry := session.DecodeRetryPipeline(opts, waitErr)
	if !decodeRetry.Enabled() {
		return session, nil
	}
	failedDevice := session.Opts().HWDevice
	slog.WarnContext(ctx, "hardware transcode failed during reconstruct; trying a safer path",
		"component", "playback",
		"playback_session_id", opts.LogSessionID(),
		"failed_device", failedDevice,
		"error", waitErr,
	)
	// The retry writes into this directory.
	_ = session.CloseProcess()
	var retry bool
	startup.StageDeadline, retry = decodeRetry.ResumeHardwareStage(deadline, failedDevice)
	if !retry {
		_ = session.Close()
		return nil, &TranscodeStartupError{Err: waitErr, FailedDevice: failedDevice}
	}
	return runTranscodeStartup(detached, decodeRetry, startup, true)
}

// WithStartupSource keeps an audio checkpoint's movie across decoder and
// tone map fallbacks that rebuild their options from the original plan.
func (opts TranscodeOpts) WithStartupSource() TranscodeOpts {
	if opts.startupSource == nil && canProbeShortAudio(opts) {
		opts.startupSource = new(atomic.Pointer[string])
	}
	return opts
}

type reconstructionSourceError struct {
	error
	revision string
}

func (e *reconstructionSourceError) Unwrap() error { return e.error }

// AfterReconstruction keeps a fresh fallback on the movie whose audio the
// failed rebuild checked, even if the final encoder only reported an exit.
func (opts TranscodeOpts) AfterReconstruction(err error) TranscodeOpts {
	if failed, ok := errors.AsType[*reconstructionSourceError](err); ok {
		opts.retryAudioRevision = failed.revision
	}
	return opts.WithStartupSource()
}

// StartAttempt starts one encoder and carries its input revision forward to
// later attempts in this startup. The live session keeps its own revision.
func (startup TranscodeStartup) StartAttempt(ctx context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
	source := opts.startupSource
	opts.startupSource = nil
	if source != nil {
		if expected := source.Load(); expected != nil {
			opts.retryAudioRevision = *expected
		}
	}
	// Reject a missing or replaced movie before recreating the output
	// directory. The encoder also checks its actual input at launch.
	if opts.retryAudioRevision != "" {
		if err := checkAudioSource(ctx, opts.InputPath, opts.retryAudioRevision); err != nil {
			return nil, &TranscodeStartupError{Err: err, FailedDevice: opts.HWDevice, RetryUnsafe: true}
		}
	}
	start := startup.Start
	if start == nil {
		start = StartTranscode
	}
	session, err := start(ctx, opts)
	// An ordinary decoder probe without an audio checkpoint keeps its
	// existing fallback policy, including High 10 rotation verification.
	if source != nil && session != nil && session.audioCheckpointActive.Load() && session.audioSourceRevision != "" {
		revision := session.audioSourceRevision
		source.CompareAndSwap(nil, &revision)
	}
	if (source != nil || opts.retryAudioRevision != "") && startupSourceUnverified(err) {
		return nil, &TranscodeStartupError{Err: err, FailedDevice: opts.HWDevice, RetryUnsafe: true}
	}
	return session, err
}

func (startup TranscodeStartup) timeout() time.Duration {
	if startup.Timeout <= 0 {
		return ManifestStartupTimeout
	}
	return startup.Timeout
}

// ResumeHardwareStage keeps a subtitle retry within the first hardware
// deadline. On expiry, only a new decode stage can start a fresh wait.
// It returns false when no such stage is available.
func (pipeline *AutoTranscodePipeline) ResumeHardwareStage(deadline time.Time, failedDevice string) (time.Time, bool) {
	if !pipeline.Enabled() {
		return time.Time{}, false
	}
	if deadline.IsZero() || pipeline.stages[pipeline.index] != autoTranscodeFullHardware {
		return time.Time{}, true
	}
	if time.Now().Before(deadline) {
		return deadline, true
	}
	return time.Time{}, pipeline.AdvanceAfterFailure(failedDevice)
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
	attempt := pipeline.current(!reconstruct)
	source := attempt.WithStartupSource().startupSource
	stageDeadline := startup.StageDeadline
	attempt.vulkanQueue = !reconstruct && !pipeline.Enabled() && attempt.VulkanQueueCandidate()
	legacyRetryUsed := false
	for {
		attempt.startupSource = source
		session, err := startup.StartAttempt(attemptCtx, attempt)
		if err != nil {
			// Validation, directory, and exec failures are not hardware
			// failures; another path cannot fix them.
			return nil, err
		}

		if attempt.vulkanQueue && session.Opts().vulkanQueue {
			return startup.waitVulkan(ctx, session, attempt, stageDeadline)
		}
		if stageDeadline.IsZero() {
			stageDeadline = time.Now().Add(startup.timeout())
		}
		var retry bool
		switch {
		case attempt.high10ProbeKey != "" && !session.Opts().SoftwareVideoDecode:
			retry, err = session.waitForHigh10Startup(attemptCtx, stageDeadline, attempt.high10ProbeKey)
		case reconstruct:
			_, err = session.WaitForGenerationManifestContext(attemptCtx, max(0, time.Until(stageDeadline)))
		default:
			session, err = startup.WaitForFreshManifest(attemptCtx, session, attempt, stageDeadline)
			if session == nil {
				return nil, err
			}
		}
		if UnsafeStartupRetry(err) {
			// A refused audio retry invalidates this run, not the
			// verified segments that preceded a reconstruction.
			if reconstruct {
				_ = session.CloseProcess()
			} else {
				_ = session.Close()
			}
			return nil, err
		}
		if retry {
			if closeErr := session.Close(); closeErr != nil {
				return nil, closeErr
			}
			// A bad file can prevent a frame. Only the standalone
			// probe can disqualify the device for other titles.
			if attemptCtx.Err() == nil {
				supportsHigh10NVDEC(attemptCtx, attempt.FFmpegPath, attempt.HWDevice)
			}
			if cause := attemptCtx.Err(); cause != nil {
				return nil, &TranscodeStartupError{Err: cause, FailedDevice: session.Opts().HWDevice}
			}
			pipeline.useHigh10SoftwareDecode()
			attempt = pipeline.Current()
			stageDeadline = time.Time{}
			continue
		}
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

		failed := session.Opts()
		failedDevice := failed.HWDevice
		next := false
		if !wasRunning {
			if time.Now().Before(stageDeadline) && pipeline.RetryOnCPUComposite(err) {
				next = true
			} else if pipeline.AdvanceAfterExit(failed) {
				stageDeadline = time.Time{}
				next = true
			} else if decodeRetry := session.legacyDecodeRetryPipeline(startup.LegacyRetry, pipeline, legacyRetryUsed, attempt, err); decodeRetry.Enabled() {
				pipeline = decodeRetry
				legacyRetryUsed = true
				next = true
			} else if !pipeline.Enabled() && !legacyRetryUsed {
				stageDeadline = time.Time{}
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
		if next && pipeline.Enabled() {
			// Reaping the previous process may have used up the time for
			// a filter retry. Recheck before launching another process.
			stageDeadline, next = pipeline.ResumeHardwareStage(stageDeadline, failedDevice)
			if !next && reconstruct {
				_ = session.Close()
			}
			attempt = pipeline.Current()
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

// WaitForFreshManifest waits for a privately owned first generation. If audio
// verification holds up startup, replace it once within the same deadline.
// The caller owns the returned session even on a readiness error, so it can
// inspect decoder diagnostics before closing it. A failed launch returns nil.
func (startup TranscodeStartup) WaitForFreshManifest(ctx context.Context, session *TranscodeSession, opts TranscodeOpts, deadline time.Time) (*TranscodeSession, error) {
	_, err := session.waitForStartupManifest(ctx, deadline)
	if !errors.Is(err, errStartupAudioPending) {
		return session, err
	}
	session, err = startup.startWithoutPadding(ctx, session, opts, deadline)
	if err != nil {
		return nil, err
	}
	_, err = session.WaitForGenerationManifestContext(ctx, max(0, time.Until(deadline)))
	return session, err
}

func (startup TranscodeStartup) startWithoutPadding(ctx context.Context, session *TranscodeSession, opts TranscodeOpts, deadline time.Time) (*TranscodeSession, error) {
	opts.HWDevice = session.Opts().HWDevice
	// Padding forced High 10 onto the CPU to reserve stdout for audio.
	// This retry waits only for a playlist and cannot verify NVDEC rotation.
	opts.resetHigh10NVDEC()
	opts.skipShortAudio = true
	opts.retryAudioRevision = session.audioSourceRevision
	if closeErr := session.Close(); closeErr != nil {
		return nil, &TranscodeStartupError{Err: closeErr, FailedDevice: opts.HWDevice, RetryUnsafe: true}
	}
	stage, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := stage.Err(); err != nil {
		return nil, &TranscodeStartupError{Err: err, FailedDevice: opts.HWDevice, WasRunning: true, RetryUnsafe: true}
	}
	session, err := startup.StartAttempt(stage, opts)
	if cause := stage.Err(); cause != nil {
		if session != nil {
			_ = session.Close()
		}
		return nil, &TranscodeStartupError{Err: cause, FailedDevice: opts.HWDevice, RetryUnsafe: true}
	}
	return session, err
}

// WaitForRegisteredManifest waits for a shared local start. Only the
// original, still registered generation can be replaced for pending audio.
// As with the ordinary generation wait, a departing request cannot cancel
// another viewer's startup. A nil session means the launch failed.
func (m *TranscodeManager) WaitForRegisteredManifest(id string, session *TranscodeSession, deadline time.Time) (*TranscodeSession, error) {
	_, err := session.waitForStartupManifest(context.Background(), deadline)
	if errors.Is(err, errStartupAudioPending) {
		session, err = m.retryRegisteredAudio(id, session, deadline)
		if err != nil {
			return session, err
		}
		_, err = session.WaitForGenerationManifest(max(0, time.Until(deadline)))
	}
	if UnsafeStartupRetry(err) {
		unlock := m.LockSessionLifecycle(id)
		defer unlock()
		if !session.StartupSuperseded() && m.CloseTranscodeSessionIf(id, session, "") {
			return nil, err
		}
		// Let the handler check and adopt the successor under its lock.
		return session, ErrSessionSuperseded
	}
	return session, err
}

// StartupSuperseded reports whether a restart took over this same session.
// Call under the lifecycle lock before closing a failed registered start.
func (s *TranscodeSession) StartupSuperseded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startupSuperseded
}

// Keep both readiness waits outside the lifecycle lock. Recheck ownership
// and readiness after taking it, since a seek or a replacement can win
// while the initial probe is still reading.
func (m *TranscodeManager) retryRegisteredAudio(id string, session *TranscodeSession, deadline time.Time) (*TranscodeSession, error) {
	unlock := m.lockSessionLifecycle(id, false)
	if unlock == nil {
		return session, nil
	}
	defer unlock()
	session.mu.Lock()
	first := session.segmentGeneration == 0 && session.restarting == nil && !session.closing
	opts := session.opts
	session.mu.Unlock()
	if !first || !time.Now().Before(deadline) {
		return session, nil
	}
	if _, err := session.getManifest(true); !errors.Is(err, errStartupAudioPending) {
		return session, nil
	}
	if !m.detachTranscodeSessionIf(id, session) {
		return session, ErrSessionSuperseded
	}
	next, err := (TranscodeStartup{}).startWithoutPadding(context.Background(), session, opts, deadline)
	if err != nil {
		return nil, err
	}
	if !m.SwapTranscodeSessionIf(id, nil, next) {
		_ = next.CloseProcess()
		return nil, ErrSessionSuperseded
	}
	return next, nil
}

// The first playlist and the rotation fixture can finish in either
// order. Verify the source revision and device only once both are ready.
// An expired attempt still takes the normal timeout cleanup path.
func (s *TranscodeSession) waitForHigh10Startup(ctx context.Context, deadline time.Time, key string) (retryHigh10 bool, err error) {
	checkCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if s.high10Ready != nil {
		select {
		case <-s.high10Ready:
		case <-s.Done(): // Wait drained the last stdout write.
		case <-checkCtx.Done():
			return false, checkCtx.Err()
		}
	}
	_, err = s.WaitForGenerationManifestContext(checkCtx, max(0, time.Until(deadline)))
	if err != nil && s.IsRunning() {
		return false, err
	}
	verified := s.verifyHigh10Frame(checkCtx, key)
	if checkCtx.Err() != nil {
		return false, checkCtx.Err()
	}
	return !verified, err
}

func (s *TranscodeSession) waitForStartupManifest(ctx context.Context, deadline time.Time) ([]byte, error) {
	remaining := max(0, time.Until(deadline))
	// Keep the last third for an unpadded start only if the files
	// are ready and their audio is still unverified.
	return s.waitForGenerationManifest(ctx, remaining, deadline.Add(-remaining/3))
}

func (s *TranscodeSession) waitForGenerationManifest(ctx context.Context, timeout time.Duration, retryAudioAt time.Time) ([]byte, error) {
	manifest, err := s.waitForManifest(ctx, timeout, true, retryAudioAt)
	if err == nil || errors.Is(err, context.Canceled) {
		return manifest, err
	}
	// Validation can finish between a manifest read and the check for
	// another attempt. Don't fall back from a generic encoder error if
	// the file changed, disappeared or could not be verified in time.
	s.mu.Lock()
	defer s.mu.Unlock()
	if startupSourceUnverified(s.waitErr) {
		return nil, &TranscodeStartupError{Err: s.waitErr, FailedDevice: s.opts.HWDevice, RetryUnsafe: true}
	}
	if !s.running && s.audioSourceRevision != "" && s.shortAudioRead.isRetried() &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrManifestNotReady)) {
		return nil, &TranscodeStartupError{Err: err, FailedDevice: s.opts.HWDevice, RetryUnsafe: true}
	}
	return nil, err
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

// gpuCompositeFailure reports whether a generation that ran with opts
// composited subtitles on hardware surfaces and its stderr shows a setup or frame
// processing failure. The one-frame probe cannot prove every source's graph or
// subtitle track, so this is how a real failure falls back to CPU compositing.
//
// Silo runs FFmpeg at -loglevel error, so every error emitted by a GPU text
// subtitle filter carries its parsed filter context ("Parsed_<filter>_"), its
// filter name prefix ("[<filter> @"), or its quoted filter name ("'<filter>'").
// Matching that directly catches both graph setup and per-frame GPU
// failures without misattributing shared Metal errors from silo_tonemap_vt.
func gpuCompositeFailure(opts TranscodeOpts, stderr string) bool {
	if nvencGPUOverlayActive(opts) {
		return strings.Contains(stderr, ffmpegFilterSetupFailure) ||
			strings.Contains(stderr, ffmpegFormatNegotiationFailure)
	}
	if !gpuTextSubtitleActive(opts) {
		return false
	}
	if qsvGPUTextSubtitleActive(opts) {
		return stderrMentionsFilter(stderr, siloSubtitlesOpenCLFilterName) ||
			stderrMentionsFilter(stderr, tonemap.IntelOpenCLSubtitleMap)
	}
	activeFilter := siloSubtitlesCUDAFilterName
	if vtGPUTextSubtitleActive(opts) {
		activeFilter = siloSubtitlesVTFilterName
	}
	return stderrMentionsFilter(stderr, activeFilter)
}

func stderrMentionsFilter(stderr, filterName string) bool {
	return strings.Contains(stderr, "Parsed_"+filterName+"_") ||
		strings.Contains(stderr, "["+filterName+" @") ||
		strings.Contains(stderr, "'"+filterName+"'")
}

var errGPUSubtitleScaleFailed = errors.New("GPU subtitle scaling failed")

// An optional scaler or its frame transfer can fail at the source's real
// size even after the small probe succeeded. Only retry the active graph.
func gpuSubtitleScaleFailure(opts TranscodeOpts, stderr string) bool {
	if _, _, ok := sdrTextDownscaleSize(opts); !ok {
		return false
	}
	var filter string
	switch opts.HWAccel {
	case transcodeHWNVENC:
		if opts.sdrCaps.siloScaleCUDA != sdrCapYes {
			return false
		}
		if stderrMentionsFilter(stderr, "hwdownload") && !nvencGPUTextSubtitleActive(opts) {
			return true
		}
		filter = siloScaleCUDAFilterName
	case transcodeHWQSV:
		if opts.sdrCaps.qsvSubtitleScale == qsvSubtitleVAAPI {
			// Either half of the two stage resize can fail at startup.
			return stderrMentionsFilter(stderr, "scale_vaapi") || stderrMentionsFilter(stderr, "hwdownload") ||
				stderrMentionsFilter(stderr, "scale")
		}
		if opts.sdrCaps.qsvSubtitleScale != sdrCapYes {
			return false
		}
		// The OpenCL transfer can fail before the scaler sees a frame.
		if strings.Contains(stderr, "opencl=ocl@va") || strings.Contains(stderr, "Failed to create CL image from plane") ||
			stderrMentionsFilter(stderr, "scale_vaapi") || stderrMentionsFilter(stderr, "hwmap") || stderrMentionsFilter(stderr, "hwdownload") {
			return true
		}
		filter = siloScaleOpenCLFilterName
	default:
		return false
	}
	return stderrMentionsFilter(stderr, filter) || strings.Contains(stderr, filter+":")
}

// classifyGenerationFailure keeps the original diagnostics and identifies
// which part of the GPU subtitle graph can be retried independently.
func classifyGenerationFailure(err error, opts TranscodeOpts, stderr string) error {
	err = classifyFFmpegFailure(err, stderr)
	if err == nil {
		return nil
	}
	if gpuSubtitleScaleFailure(opts, stderr) {
		return &gpuSubtitleFailedError{err: err, kind: errGPUSubtitleScaleFailed}
	}
	if gpuCompositeFailure(opts, stderr) {
		return &gpuSubtitleFailedError{err: err, kind: ErrGPUCompositeFailed}
	}
	return err
}

type gpuSubtitleFailedError struct{ err, kind error }

func (e *gpuSubtitleFailedError) Error() string { return e.err.Error() }

func (e *gpuSubtitleFailedError) Unwrap() error { return e.err }

func (e *gpuSubtitleFailedError) Is(target error) bool { return target == e.kind }

func (opts *TranscodeOpts) retryGPUSubtitleFilter(cause error) bool {
	switch {
	case !opts.gpuSubtitleScaleFailed && errors.Is(cause, errGPUSubtitleScaleFailed):
		opts.gpuSubtitleScaleFailed = true
	case !opts.gpuCompositeFailed && errors.Is(cause, ErrGPUCompositeFailed):
		opts.gpuCompositeFailed = true
	default:
		return false
	}
	return true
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
// A failed GPU subtitle filter is answered first. Retry the same GPU decode
// and encoder with the stock scaler or the CPU subtitle compositor, then
// the order above when the attempt was HardwareDecodeRetryEligible. A
// tone-mapped attempt gets only the first stage, because its graph names its
// executor.
//
// The returned pipeline is disabled (Enabled reports false) when the cause is
// any other failure or the attempt was not HardwareDecodeRetryEligible.
func NewSoftwareDecodeRetryPipeline(failed TranscodeOpts, cause error) *AutoTranscodePipeline {
	retry := failed
	if retry.retryGPUSubtitleFilter(cause) {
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
	retry.SoftwareVideoDecode = true
	return newResolvedAutoTranscodePipeline(retry, newAutoTranscodePipelineCache())
}

// DecodeRetryPipeline accounts for the decoder and device the process
// actually used. Keep an HDR subtitle retry on the GPU which already
// decoded the source. A subsequent device retry still has the full list.
func (s *TranscodeSession) DecodeRetryPipeline(configured TranscodeOpts, cause error) *AutoTranscodePipeline {
	pipeline := NewSoftwareDecodeRetryPipeline(configured, cause)
	if pipeline.Enabled() {
		failed := s.Opts()
		if !pipeline.selectDistinctRetry(failed) {
			pipeline.enabled = false
		} else if failed.ToneMapMode == tonemap.ModeHardware && errors.Is(cause, ErrGPUCompositeFailed) {
			pipeline.base.HWDevice = failed.HWDevice
			pipeline.base.AvoidHWDevice = ""
		}
	}
	return pipeline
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
func (s *TranscodeSession) legacyDecodeRetryPipeline(policy TranscodeStartupRetry, pipeline *AutoTranscodePipeline, legacyRetryUsed bool, failed TranscodeOpts, cause error) *AutoTranscodePipeline {
	if policy == TranscodeStartupRetryNone || pipeline.Enabled() || legacyRetryUsed {
		return &AutoTranscodePipeline{base: failed}
	}
	return s.DecodeRetryPipeline(failed, cause)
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
