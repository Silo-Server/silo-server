package chapterthumbs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

type FrameExtractOptions struct {
	InputPath            string
	SeekSeconds          float64
	FFmpegPath           string
	HWAccel              string
	HWDevice             string
	ToneMap              bool
	ToneMapSource        tonemap.SourceKind
	Profile81RPU         bool // see mediasample.ToneMap
	AllowSoftwareToneMap bool
	// Width caps the output JPEG's display width, keeping aspect ratio and
	// leaving narrower sources un-upscaled. Zero keeps the full display size.
	Width int
	// VideoBitDepth is the primary video stream's bit depth, or zero when
	// unknown (used to pick the VideoToolbox surface download format).
	VideoBitDepth int
	// RunFunc runs ffmpeg in place of a process; tests set it. It returns the
	// JPEG frame, or an error whose text carries ffmpeg's log.
	RunFunc func(ctx context.Context, ffmpegPath string, args []string) ([]byte, error)

	loadCapabilities func(ctx context.Context, ffmpegPath string) (mediasample.Capabilities, error)
	resolveHWAccel   func(ctx context.Context, hwAccel, ffmpegPath, hwDevice string) string
	isIntelVAAPI     func(device string) bool
}

const (
	hwAccelNone                = "none"
	cpuFallbackFailed          = "; cpu fallback failed: "
	reasonChapterExtractFailed = "chapter_extract_failed"
	reasonChapterNoFrame       = "chapter_no_frame"
	reasonChapterUploadFailed  = "chapter_upload_failed"
	reasonDecodeInvalidData    = "decode_invalid_data"
	reasonFFmpegProbeFailed    = "ffmpeg_probe_failed"
	reasonHDRPolicyDisabled    = "hdr_policy_disabled"
	reasonToneMapUnsupported   = "tonemap_unsupported"
	reasonHWKilled             = "hw_killed"
	reasonHWTimeout            = "hw_timeout"
	reasonCPUTimeout           = "cpu_timeout"
	// extractThreads caps filter and encoder threads per single-frame ffmpeg
	// run so background frame extraction does not spawn a filter thread per
	// host core (matching trickplay's runThreads). mediasample leaves the
	// decoder at ffmpeg's default for images, so the seek still finishes
	// within the extraction budgets.
	extractThreads = 2
	// softwareToneMapProbeTimeout budgets the ffmpeg capability listings
	// that HDR tone mapping needs before its first extraction; see
	// mediasample.LoadCapabilities.
	softwareToneMapProbeTimeout = mediasample.CapabilitiesTimeout
)

// ExtractFrame extracts the frame at opts.SeekSeconds as a JPEG through
// mediasample. It returns the frame, or a failure reason (one of the reason
// constants above) and the error.
func ExtractFrame(ctx context.Context, opts FrameExtractOptions) ([]byte, string, error) {
	ffmpegPath := playback.ResolveFFmpegPath(opts.FFmpegPath)
	resolveHWAccel := opts.resolveHWAccel
	if resolveHWAccel == nil {
		resolveHWAccel = playback.ResolveHWAccelWithFFmpegContext
	}
	resolvedAccel := resolveHWAccel(ctx, opts.HWAccel, ffmpegPath, opts.HWDevice)

	allowSoftwareFallback := opts.AllowSoftwareToneMap || tonemap.IsSDRSource(opts.ToneMapSource)
	attempts := extractAttempts(resolvedAccel, opts.ToneMap, allowSoftwareFallback)
	plan := extractPlan{attempts: attempts, accel: resolvedAccel, toneMap: opts.ToneMap}
	req := mediasample.Request{
		Input:         opts.InputPath,
		At:            &mediasample.At{Seconds: opts.SeekSeconds},
		Images:        &mediasample.ImageOutput{Width: opts.Width},
		Attempts:      attempts,
		Threads:       extractThreads,
		VideoBitDepth: mediasample.VideoBitDepthHint(opts.VideoBitDepth),
	}
	if opts.ToneMap {
		req.Images.ToneMap = &mediasample.ToneMap{
			AllowSoftware: opts.AllowSoftwareToneMap,
			Source:        opts.ToneMapSource,
			Profile81RPU:  opts.Profile81RPU,
		}
	}
	runner := mediasample.Runner{
		FFmpegPath:   ffmpegPath,
		HWAccel:      resolvedAccel,
		HWDevice:     opts.HWDevice,
		Workload:     processmetrics.Thumbnail,
		Capabilities: opts.loadCapabilities,
		IsIntelVAAPI: opts.isIntelVAAPI,
		Fallback:     plan.fallback,
	}
	if opts.RunFunc != nil {
		runner.Exec = execRunFunc(opts.RunFunc)
	}
	result, err := runner.Run(ctx, req)
	if err != nil && ctx.Err() == nil && opts.ToneMap && opts.Profile81RPU && plan.gpuFailed(err) {
		// Some GPUs convert HDR10 but not the RPU. The base layer still gives
		// an image where no software attempt could.
		req.Images.ToneMap.Profile81RPU = false
		result, err = runner.Run(ctx, req)
	}
	if err != nil {
		reason, err := plan.failure(err)
		return nil, reason, err
	}
	return result.Images[0].JPEG, "", nil
}

// extractAttempts plans the decode attempts. A backend that decodes images in
// hardware (QSV, VAAPI, VideoToolbox, NVENC/CUDA) tries hardware first and
// falls back to software, unless tone mapping is needed and software tone
// mapping is not allowed. Any other configured backend tries an SDR frame
// twice in software, first on the hardware attempt's shorter budget. Without a
// backend there is one software attempt.
func extractAttempts(accel string, toneMap bool, allowSoftwareToneMap bool) []mediasample.Attempt {
	software := extractAttempt(false, false, toneMap)
	switch {
	case mediasample.SupportsHardwareImages(accel):
		attempts := []mediasample.Attempt{extractAttempt(true, true, toneMap)}
		if !toneMap || allowSoftwareToneMap {
			attempts = append(attempts, software)
		}
		return attempts
	case accel != hwAccelNone && !toneMap:
		return []mediasample.Attempt{extractAttempt(false, true, false), software}
	}
	return []mediasample.Attempt{software}
}

// extractAttempt is one attempt, on the hardware or software time budget.
func extractAttempt(hardware bool, hardwareBudget bool, hdr bool) mediasample.Attempt {
	return mediasample.Attempt{
		Hardware:       hardware,
		TimeoutSeconds: extractTimeoutForAttempt(hardwareBudget, hdr).Seconds(),
	}
}

// execRunFunc runs a RunFunc in place of ffmpeg. Its error text carries
// ffmpeg's log, so it becomes the log mediasample classifies.
func execRunFunc(run func(ctx context.Context, ffmpegPath string, args []string) ([]byte, error)) mediasample.ExecFunc {
	return func(ctx context.Context, name string, args []string, _ io.Reader, stdout, stderr io.Writer) error {
		data, err := run(ctx, name, args)
		if err != nil {
			_, _ = io.WriteString(stderr, err.Error())
			return err
		}
		_, err = stdout.Write(data)
		return err
	}
}

// extractPlan is one extraction's attempts and the settings that shaped
// them. It maps failed attempts to the persisted reasons with the rules
// chapter thumbnails have always used, which mediasample.Classify does not
// share: the stored reasons decide per-file backoff (see
// shouldApplyFileFailure).
type extractPlan struct {
	attempts []mediasample.Attempt
	accel    string
	toneMap  bool
}

// fallback reports whether a failed attempt moves on to the next one. Only a
// hardware attempt ends the run early: when its decode found invalid data,
// which software decoding would find too, or when tone mapping was refused
// before ffmpeg started (policy disabled, missing filter for the source
// signal, or failed capability listing), which the software attempt would
// repeat.
func (p extractPlan) fallback(attempt mediasample.Attempt, failure mediasample.AttemptError) bool {
	if !attempt.Hardware {
		return true
	}
	if p.refusedToneMap(attempt, failure) {
		return false
	}
	return p.reason(attempt, failure, true) != reasonDecodeInvalidData
}

// gpuFailed reports whether ffmpeg failed on the plan's only attempt, on a GPU,
// in a way that another filter graph could avoid.
func (p extractPlan) gpuFailed(err error) bool {
	var runErr *mediasample.Error
	return errors.As(err, &runErr) && len(p.attempts) == 1 && len(runErr.Attempts) == 1 && p.attempts[0].Hardware &&
		runErr.Reason == mediasample.ReasonExit && p.fallback(p.attempts[0], runErr.Attempts[0])
}

// failure turns a failed run into the persisted reason and error. The reason
// is the last attempt's. When a second attempt ran, the error reports both,
// as "hardware extraction failed: ...; cpu fallback failed: ...".
func (p extractPlan) failure(err error) (string, error) {
	var runErr *mediasample.Error
	if !errors.As(err, &runErr) || len(runErr.Attempts) == 0 {
		return reasonChapterExtractFailed, wrapReason(reasonChapterExtractFailed, err)
	}
	failed := runErr.Attempts
	reasons := make([]string, len(failed))
	errs := make([]error, len(failed))
	for i, attempt := range failed {
		// Every attempt but the last planned one runs on the hardware budget
		// and reports as the hardware stage, even a software one.
		lastPlanned := i == len(p.attempts)-1
		reasons[i] = p.reason(p.attempts[i], attempt, lastPlanned)
		errs[i] = wrapReason(reasons[i], &mediasample.Error{Reason: attempt.Reason, Attempts: []mediasample.AttemptError{attempt}})
	}
	last := len(failed) - 1
	if last == 0 {
		return reasons[0], errs[0]
	}
	return reasons[last], fmt.Errorf("hardware extraction failed: %w"+cpuFallbackFailed+"%w", errs[0], errs[last])
}

// reason maps a failed attempt to the persisted reason. lastPlanned reports
// whether no attempt follows it in the plan; the others report as the
// hardware stage. A frame over mediasample's size limits is invalid data: the
// file will produce it again on any decoder.
func (p extractPlan) reason(attempt mediasample.Attempt, failure mediasample.AttemptError, lastPlanned bool) string {
	if errors.Is(failure.Err, mediasample.ErrImageTooLarge) {
		return reasonDecodeInvalidData
	}
	hardwareStage := attempt.Hardware || !lastPlanned
	switch failure.Reason {
	case mediasample.ReasonCapabilities:
		return reasonFFmpegProbeFailed
	case mediasample.ReasonUnsupported:
		// Refused before ffmpeg started. A hardware attempt that the host
		// cannot build (no render device) and that software follows is an
		// ordinary failure; every other refusal leaves no way to tone map.
		if attempt.Hardware && !lastPlanned && !p.refusedToneMap(attempt, failure) {
			return reasonChapterExtractFailed
		}
		return reasonToneMapUnsupported
	case mediasample.ReasonExit, mediasample.ReasonTimeout:
	default:
		return reasonChapterExtractFailed
	}
	message := failure.StderrTail
	if failure.Err != nil {
		message = failure.Err.Error() + " (" + failure.StderrTail + ")"
	}
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(message, "No such filter") || strings.Contains(message, "tonemap") && strings.Contains(message, "Error"):
		return reasonToneMapUnsupported
	case strings.Contains(lower, "invalid nal unit size"),
		strings.Contains(lower, "error splitting the input into nal units"),
		strings.Contains(lower, "invalid data found when processing input"),
		strings.Contains(lower, "invalid as first byte of an ebml number"),
		// -max_pixels refused every video stream.
		failure.Reason == mediasample.ReasonExit && strings.Contains(lower, "exceeds specified max pixel count"):
		return reasonDecodeInvalidData
	case hardwareStage && strings.Contains(message, "signal: killed"):
		return reasonHWKilled
	case failure.Reason == mediasample.ReasonTimeout || isDeadlineError(failure.Err):
		if hardwareStage {
			return reasonHWTimeout
		}
		return reasonCPUTimeout
	}
	return reasonChapterExtractFailed
}

// refusedToneMap reports a hardware HDR attempt refused before ffmpeg started
// because of tone-mapping policy, missing filters for the source signal, or a
// failed capability listing. A missing render device does not wrap
// ErrToneMapUnsupported and still falls back to software.
func (p extractPlan) refusedToneMap(attempt mediasample.Attempt, failure mediasample.AttemptError) bool {
	if !attempt.Hardware || !p.toneMap {
		return false
	}
	if failure.Reason == mediasample.ReasonCapabilities {
		return true
	}
	return failure.Reason == mediasample.ReasonUnsupported && errors.Is(failure.Err, mediasample.ErrToneMapUnsupported)
}

func isDeadlineError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), context.DeadlineExceeded.Error())
}

func extractTimeoutForAttempt(hardware bool, hdr bool) time.Duration {
	if hardware {
		if hdr {
			return hwExtractTimeoutHDR
		}
		return hwExtractTimeoutSDR
	}
	if hdr {
		return cpuExtractTimeoutHDR
	}
	return cpuExtractTimeoutSDR
}
