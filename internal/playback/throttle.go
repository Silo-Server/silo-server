// internal/playback/throttle.go
package playback

import (
	"context"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// throttleCheckInterval is how often the throttler checks the gap while
	// FFmpeg runs. A GPU encode covers half a minute of media in a second and a
	// copy several minutes, so a slower check lets FFmpeg run far past the
	// threshold and fills the disk with segments nobody may watch.
	throttleCheckInterval = 250 * time.Millisecond
	// pausedCheckInterval is how often it checks a held FFmpeg, whose gap
	// closes only as fast as the client plays.
	pausedCheckInterval = 5 * time.Second
	// resumeMarginDivisor sets how far the gap closes before a held FFmpeg runs
	// again: a tenth of the threshold. Without the margin, every segment the
	// client plays would wake the encoder for a moment's work.
	resumeMarginDivisor = 10

	// minThresholdSeconds is the minimum allowed throttle threshold.
	minThresholdSeconds = 60

	// maxCountedSegmentSeconds caps how much of the buffer one copied segment
	// counts for. A gap in the source's timestamps can list a segment as far
	// longer than the media in it, and counting all of that would hold FFmpeg
	// with little to play. At half the minimum threshold, FFmpeg is also never
	// held with fewer than two segments left for the client to download.
	maxCountedSegmentSeconds = minThresholdSeconds / 2

	// unplacedSegmentHold is how long a request for a copied segment that
	// FFmpeg's playlist can't place yet keeps FFmpeg running on toward it. The
	// player asks again well within it, and a request nobody repeats stops
	// counting.
	unplacedSegmentHold = 30 * time.Second
)

// Server settings that control transcode throttling, and the values that apply
// while a setting has no stored value. The admin settings defaults reference
// these so the settings form and the runtime agree.
const (
	TranscodeThrottleEnabledSettingKey = "enable_transcode_throttle"
	TranscodeThrottleSecondsSettingKey = "transcode_throttle_seconds"
	DefaultTranscodeThrottleEnabled    = true
	DefaultTranscodeThrottleSeconds    = 300
)

// TranscodeThrottleSettings reads the server settings controlling how far
// FFmpeg may run ahead of a client.
type TranscodeThrottleSettings interface {
	Get(context.Context, string) (string, error)
}

// TranscodeThrottleStarter is implemented by TranscodeSession and kept small
// so every playback frontend can share the settings policy.
type TranscodeThrottleStarter interface {
	StartThrottler(int)
}

// ConfiguredTranscodeThrottleSeconds resolves the configured forward-buffer
// duration. Zero means throttling is disabled. The resolved value can cross a
// node boundary without giving the executor access to the API server's settings
// store.
func ConfiguredTranscodeThrottleSeconds(ctx context.Context, settings TranscodeThrottleSettings) int {
	if settings == nil {
		return 0
	}
	// An unreadable setting disables throttling rather than overriding a
	// stored "false" with the default.
	raw, err := settings.Get(ctx, TranscodeThrottleEnabledSettingKey)
	if err != nil {
		return 0
	}
	enabled := DefaultTranscodeThrottleEnabled
	if raw = strings.TrimSpace(raw); raw != "" {
		enabled = strings.EqualFold(raw, "true")
	}
	if !enabled {
		return 0
	}
	threshold := DefaultTranscodeThrottleSeconds
	if raw, _ := settings.Get(ctx, TranscodeThrottleSecondsSettingKey); raw != "" {
		if configured, err := strconv.Atoi(raw); err == nil && configured > 0 {
			threshold = max(configured, minThresholdSeconds)
		}
	}
	return threshold
}

// StartConfiguredTranscodeThrottler starts throttling when enabled, using the
// configured forward-buffer duration or DefaultTranscodeThrottleSeconds.
func StartConfiguredTranscodeThrottler(ctx context.Context, settings TranscodeThrottleSettings, starter TranscodeThrottleStarter) {
	if starter == nil {
		return
	}
	if threshold := ConfiguredTranscodeThrottleSeconds(ctx, settings); threshold > 0 {
		starter.StartThrottler(threshold)
	}
}

// TranscodeThrottler pauses and resumes an FFmpeg process by sending
// interactive commands to its stdin. It monitors the gap
// between the transcode position (segments produced) and the client's
// download position (highest segment fetched).
type TranscodeThrottler struct {
	session          *TranscodeSession
	stdinPipe        io.WriteCloser
	thresholdSeconds int
	segmentDuration  int
	paused           bool
	stopCh           chan struct{}
	mu               sync.Mutex
}

// NewTranscodeThrottler creates a throttler. thresholdSeconds is clamped
// to a minimum of 60.
func NewTranscodeThrottler(session *TranscodeSession, stdinPipe io.WriteCloser, thresholdSeconds, segmentDuration int) *TranscodeThrottler {
	if thresholdSeconds < minThresholdSeconds {
		thresholdSeconds = minThresholdSeconds
	}
	return &TranscodeThrottler{
		session:          session,
		stdinPipe:        stdinPipe,
		thresholdSeconds: thresholdSeconds,
		segmentDuration:  segmentDuration,
		stopCh:           make(chan struct{}),
	}
}

// Start launches the background check goroutine.
func (t *TranscodeThrottler) Start() {
	go t.run()
}

// Stop signals the check goroutine to exit. If FFmpeg is currently paused,
// it sends a resume command before stopping.
func (t *TranscodeThrottler) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()

	select {
	case <-t.stopCh:
		return // already stopped
	default:
	}

	if t.paused {
		t.sendResume()
	}
	close(t.stopCh)
}

// throttled reports whether the throttler holds the session's FFmpeg.
func (s *TranscodeSession) throttled() bool {
	s.mu.Lock()
	t := s.throttler
	s.mu.Unlock()
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.paused
}

func (t *TranscodeThrottler) run() {
	timer := time.NewTimer(throttleCheckInterval)
	defer timer.Stop()

	for {
		select {
		case <-t.stopCh:
			return
		case <-timer.C:
			if !t.session.IsRunning() {
				return
			}
			t.CheckOnce()
			timer.Reset(t.checkInterval())
		}
	}
}

// checkInterval returns how long to wait before the next check.
func (t *TranscodeThrottler) checkInterval() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.paused {
		return pausedCheckInterval
	}
	return throttleCheckInterval
}

// CheckOnce performs a single throttle check. Exported for testing.
func (t *TranscodeThrottler) CheckOnce() {
	progress := t.session.SegmentProgress(time.Now())
	if progress.ProducedHead < progress.StartSegmentNumber {
		return
	}

	if progress.SegmentDuration <= 0 {
		progress.SegmentDuration = t.segmentDuration
	}
	gap := t.session.secondsAhead(progress)
	threshold := float64(t.thresholdSeconds)

	t.mu.Lock()
	defer t.mu.Unlock()

	// A check that read progress before Stop took the lock sends nothing. Its
	// replacement never saw a pause sent here, so it would not resume it.
	select {
	case <-t.stopCh:
		return
	default:
	}

	// Never pause on output the current ffmpeg process did not produce. A
	// manifest left behind by an earlier generation in the same output
	// directory reports that generation's head, which after a restart at an
	// earlier position looks like an enormous buffer. Pausing on it stops the
	// new process before it writes its first segment, so the manifest never
	// refreshes and the gap never shrinks: the stream deadlocks until the user
	// seeks. Resume instead if a previous check already paused on stale output.
	if progressPredatesGeneration(progress) {
		if t.paused {
			log.Printf("playback: throttler resuming ffmpeg (produced output predates current generation)")
			t.sendResume()
			t.paused = false
		}
		return
	}

	if gap >= threshold && !t.paused {
		log.Printf("playback: throttler pausing ffmpeg (gap=%.0fs, threshold=%ds)", gap, t.thresholdSeconds)
		t.sendPause()
		t.paused = true
	} else if gap < threshold-threshold/resumeMarginDivisor && t.paused {
		log.Printf("playback: throttler resuming ffmpeg (gap=%.0fs, threshold=%ds)", gap, t.thresholdSeconds)
		t.sendResume()
		t.paused = false
	}
}

// secondsAhead returns how many seconds of media FFmpeg has produced past the
// client's position. Encoded segments all have the requested length. Copied
// ones are cut at the source's keyframes, so they count for the duration the
// playlist gives them, up to maxCountedSegmentSeconds. A copy is never ahead of
// a segment a request is waiting for.
func (s *TranscodeSession) secondsAhead(progress SegmentProgress) float64 {
	first, head := max(progress.LastRequestedSegment, s.awaitedCopySegment(time.Now()))+1, progress.ProducedHead
	nominal := float64(progress.SegmentDuration)
	ahead := 0.0
	count := func(duration float64) {
		if !(duration > 0) {
			duration = nominal
		}
		ahead += min(duration, maxCountedSegmentSeconds)
	}
	switch {
	case s.copyGroups != nil:
		durations := s.copyPlan.durations
		for n := max(first, 0); n <= min(head, len(durations)-1); n++ {
			count(durations[n])
		}
	case progress.copySegments != nil:
		// The newest entries are last, so this walks only the lead.
		for i := len(progress.copySegments) - 1; i >= 0 && progress.copySegments[i].number >= first; i-- {
			if progress.copySegments[i].number <= head {
				count(progress.copySegments[i].duration)
			}
		}
	default:
		ahead = float64(head-progress.LastRequestedSegment) * nominal
	}
	return ahead
}

// awaitedCopySegment returns the highest segment the player of a copy is
// waiting for, or -1: one with a request open now, or one that
// noteUnplacedSegment recorded within unplacedSegmentHold.
func (s *TranscodeSession) awaitedCopySegment(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	awaited := -1
	if now.Sub(s.unplacedSegmentAt) < unplacedSegmentHold {
		awaited = s.unplacedSegment
	}
	for segNum := range s.segmentWaiters {
		awaited = max(awaited, segNum)
	}
	return awaited
}

// noteUnplacedSegment records a request for a copied segment that FFmpeg's
// playlist can't place in the source yet, so FFmpeg can't restart there. A
// copy without a keyframe plan, rebuilt after its node was lost, starts over
// from its first segment, and holding FFmpeg a full buffer past that would
// leave the player asking forever. Of a parallel fetch's requests, the highest
// counts.
func (s *TranscodeSession) noteUnplacedSegment(segNum int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if segNum >= s.unplacedSegment || now.Sub(s.unplacedSegmentAt) >= unplacedSegmentHold {
		s.unplacedSegment, s.unplacedSegmentAt = segNum, now
	}
}

// progressPredatesGeneration reports whether the produced head was read from a
// manifest written before the current ffmpeg process started, i.e. by an
// earlier generation of this session or by a previous session that shared the
// output directory. A session with no generation timestamp (never started a
// process, as in tests) carries no staleness information and is treated as
// current.
func progressPredatesGeneration(progress SegmentProgress) bool {
	if progress.GenerationStartedAt.IsZero() || !progress.HasManifest {
		return false
	}
	return progress.ManifestModTime.Before(progress.GenerationStartedAt)
}

func (t *TranscodeThrottler) sendPause() {
	t.sendCommand("p")
}

func (t *TranscodeThrottler) sendResume() {
	t.sendCommand("u")
}

// sendCommand writes an interactive FFmpeg command to stdin. Errors are logged
// but not returned, which handles dead pipes from externally killed FFmpeg.
func (t *TranscodeThrottler) sendCommand(command string) {
	if _, err := t.stdinPipe.Write([]byte(command)); err != nil {
		log.Printf("playback: throttler stdin write error (ffmpeg may have exited): %v", err)
	}
}
