package trickplay

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

// Attempt timeouts grow with the samples a request decodes: a base for
// opening the input, plus a per-sample allowance generous enough for a 4K
// HDR keyframe decoded and tone mapped in software at idle priority on a
// busy host. A run that outlives it is stuck, not slow. A read that decodes
// every reference picture of the sampled span gets that span's playing time
// on top (see mediasample.Request.AttemptSeconds).
const (
	attemptBaseSeconds       = 120
	hardwareSecondsPerSample = 0.5
	softwareSecondsPerSample = 2.0
	maxAttemptTimeoutSeconds = 6 * 60 * 60
)

// AttemptPlan is the attempts of a request for n samples when hardware may
// decode: hardware first and software after a hardware failure, each with a
// timeout for n samples. Without hardware it is one software attempt.
func AttemptPlan(hardware bool, n int) []mediasample.Attempt {
	software := mediasample.Attempt{TimeoutSeconds: attemptTimeout(softwareSecondsPerSample, n)}
	if !hardware {
		return []mediasample.Attempt{software}
	}
	return []mediasample.Attempt{{Hardware: true, TimeoutSeconds: attemptTimeout(hardwareSecondsPerSample, n)}, software}
}

func attemptTimeout(perSample float64, n int) float64 {
	return min(attemptBaseSeconds+perSample*float64(n), maxAttemptTimeoutSeconds)
}

// LocalExtractor makes sheets with this server's ffmpeg, on the hardware
// playback.hw_accel and playback.hw_device name.
type LocalExtractor struct {
	settings SettingsReader
	hardware *mediasample.HardwareResolver
	// resolving pairs each run's Set with its Backend, so concurrent runs
	// across a settings change never resolve another run's accelerator.
	resolving sync.Mutex
	logger    *slog.Logger
	// exec replaces ffmpeg in tests.
	exec mediasample.ExecFunc
}

// NewLocalExtractor returns an extractor configured by settings.
func NewLocalExtractor(settings SettingsReader) *LocalExtractor {
	return &LocalExtractor{
		settings: settings,
		hardware: mediasample.NewHardwareResolver("", ""),
		logger:   slog.Default().With("component", "trickplay"),
	}
}

// Extract runs req on this server.
func (e *LocalExtractor) Extract(ctx context.Context, _ *Job, req mediasample.Request) (mediasample.Result, error) {
	ffmpeg := playback.ResolveFFmpegPath(readSetting(ctx, e.settings, ffmpegPathSetting))
	accel := readSetting(ctx, e.settings, hwAccelSetting)
	if accel == "" {
		accel = "auto"
	}
	hwDevice := readSetting(ctx, e.settings, hwDeviceSetting)
	e.resolving.Lock()
	e.hardware.Set(accel, hwDevice)
	resolved, device := e.hardware.Backend(ctx, ffmpeg)
	e.resolving.Unlock()
	hardware := mediasample.SupportsHardwareSheets(resolved)
	req.Attempts = AttemptPlan(hardware, len(req.Samples.Seconds))
	runner := mediasample.Runner{
		FFmpegPath: ffmpeg,
		Workload:   processmetrics.Trickplay,
		Exec:       e.exec,
		Fallback:   e.fallback(ctx, resolved),
	}
	if hardware {
		runner.HWAccel, runner.HWDevice = resolved, device
	}
	result, err := runner.Run(ctx, req)
	if ctx.Err() == nil && InputUnreadable(err) {
		return result, &inputError{err: err}
	}
	return result, err
}

// InputUnreadable reports whether a sampling run failed because ffmpeg could
// not open its input: an absent mount or a permission problem on the host
// that ran it, which says nothing about the file. Opening media stays in the
// subprocess, where the attempt timeout and caller cancellation apply to
// input opening too, so this reads ffmpeg's log. Only the last attempt that
// ran ffmpeg counts: it is the software one when software ran, and a hardware
// attempt's log can name a missing driver or device node that has nothing to
// do with the input. An attempt refused before ffmpeg started, such as a
// software attempt without a tone-map filter, has no log.
func InputUnreadable(err error) bool {
	failure, ok := errors.AsType[*mediasample.Error](err)
	if !ok {
		return false
	}
	for i := len(failure.Attempts) - 1; i >= 0; i-- {
		if tail := failure.Attempts[i].StderrTail; tail != "" {
			message := strings.ToLower(tail)
			return strings.Contains(message, "no such file or directory") || strings.Contains(message, "permission denied")
		}
	}
	return false
}

// fallback moves a failed hardware attempt on to software, logging the
// first failure per accelerator and every ffmpeg crash loudly. An input that
// has no video stream fails the same way in software, so that ends the run. A
// GPU that cannot decode a file's codec is no fault of the accelerator and is
// not its first failure.
func (e *LocalExtractor) fallback(ctx context.Context, accel string) func(mediasample.Attempt, mediasample.AttemptError) bool {
	return func(attempt mediasample.Attempt, failure mediasample.AttemptError) bool {
		if !attempt.Hardware {
			WarnCrash(ctx, e.logger, failure)
			return true
		}
		cause := failure.Cause()
		if cause == mediasample.ReasonNoStream {
			WarnCrash(ctx, e.logger, failure)
			return false
		}
		level := slog.LevelDebug
		first := cause != mediasample.ReasonUnsupported && e.hardware.FirstFailure(accel)
		if first || failure.Crashed() {
			level = slog.LevelWarn
		}
		e.logger.Log(ctx, level, "trickplay hardware decode failed; using software",
			"decoder", failure.Decoder, "reason", failure.Reason, "error", failure.Err, "stderr_tail", failure.StderrTail)
		return true
	}
}

// WarnCrash logs an attempt whose ffmpeg crashed, and nothing for any other
// failure. The run itself can still succeed on a later attempt.
func WarnCrash(ctx context.Context, logger *slog.Logger, failure mediasample.AttemptError) {
	if !failure.Crashed() {
		return
	}
	// On a transcode node ffmpeg's log can name a relayed input, a capability.
	logger.WarnContext(ctx, "ffmpeg crashed while making seek previews",
		"decoder", failure.Decoder, "error", failure.Err, "stderr_tail", fspath.RedactRelayed(failure.StderrTail))
}

func readSetting(ctx context.Context, settings SettingsReader, key string) string {
	if settings == nil {
		return ""
	}
	value, err := settings.Get(ctx, key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}
