package playback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"
)

const (
	postRestartSegmentWaitTimeout = 30 * time.Second
	initSegmentWaitTimeout        = 10 * time.Second
	segmentRecoveryNodeComponent  = "transcodenode"
)

// SegmentRecoveryOptions configures OpenSegmentWithRecovery for one HLS
// serving surface.
type SegmentRecoveryOptions struct {
	// SessionID identifies the upstream playback/transcode session in logs.
	SessionID string
	// PlaybackSessionID, when set, is the playback session logs are filed
	// under instead of SessionID (a transcode node's transport id).
	PlaybackSessionID string
	// Component sets the slog "component" attribute (e.g. "api", "jellycompat",
	// or "transcodenode").
	Component string
	// PlaySession, when non-empty, sets the slog "play_session" attribute.
	PlaySession string
	// SegmentNumberName overrides segmentName when parsing the requested
	// segment number (e.g. Jellyfin passes segmentId separately from the
	// container extension, which can contain additional dots).
	SegmentNumberName string
	// Restart resolves and restarts one missing numbered segment under the
	// caller's per-session lifecycle lock. A padded run's replacement may
	// outlive the request if the client cancels while it waits for the lock
	// or while the restart is running.
	Restart func(ctx context.Context, segNum int, seenGeneration time.Time) (SegmentRecoveryTarget, bool, error)
	// CopyLookaheadTimeout, when positive, briefly waits for segNum+1 after a
	// copy-video seek restart so the first resumed playback window is less
	// brittle.
	CopyLookaheadTimeout time.Duration
}

// OpenSegmentWithRecovery opens an HLS segment from session, waiting for an
// active transcode or triggering a locked seek-restart when the segment is not
// yet on disk. Non-numbered segments (such as init.mp4) wait briefly while the
// session is running without triggering a restart.
func OpenSegmentWithRecovery(
	ctx context.Context,
	session *TranscodeSession,
	segmentName string,
	opts SegmentRecoveryOptions,
) (*SegmentLease, error) {
	parseName := opts.SegmentNumberName
	if parseName == "" {
		parseName = segmentName
	}
	segNum, parseErr := ParseSegmentNumber(parseName)
	lease, err := session.OpenSegment(segmentName)
	if !errors.Is(err, ErrSegmentNotFound) {
		if err == nil && parseErr == nil {
			session.noteSegmentRequest(segNum)
		}
		return lease, err
	}

	if parseErr != nil {
		if session.IsRunning() {
			// Non-numbered segment (e.g., init.mp4 for fMP4 HLS).
			// Wait briefly — the init segment is written almost immediately.
			return session.WaitForOpenSegmentContext(ctx, segmentName, initSegmentWaitTimeout)
		}
		return nil, err
	}

	// Other requests of a parallel fetch see this one while it waits or
	// restarts FFmpeg (see segment_prefetch.go). It is decided against the
	// requests before it, then counted for those after it.
	stopAwaiting := session.awaitSegment(segNum)
	defer stopAwaiting()
	now := time.Now()
	dropped := session.lastDroppedAudioRead()
	decision := session.SegmentRecoveryDecision(segNum, now)
	session.noteSegmentRequest(segNum)
	lastProducedAgeMS := int64(-1)
	if !decision.Progress.LastProducedAt.IsZero() {
		lastProducedAgeMS = now.Sub(decision.Progress.LastProducedAt).Milliseconds()
	}

	baseLogger := segmentRecoveryBaseLogger(opts, segmentName)
	decisionLogger := baseLogger.With(
		"requested_segment", segNum,
		"produced_head", decision.Progress.ProducedHead,
		"last_requested_segment", decision.Progress.LastRequestedSegment,
		"start_segment_number", decision.Progress.StartSegmentNumber,
		"last_produced_age_ms", lastProducedAgeMS,
		"wait_timeout_ms", decision.WaitTimeout.Milliseconds(),
		"restart_on_timeout", decision.RestartOnTimeout,
		"reason", decision.Reason,
	)
	decisionLogger.InfoContext(ctx, "transcode segment missing")

	if decision.Wait {
		decisionLogger.InfoContext(ctx, "transcode segment wait")
		lease, err = session.WaitForOpenSegmentContext(ctx, segmentName, decision.WaitTimeout)
		if errors.Is(err, ErrSegmentNotFound) && !decision.RestartOnTimeout && session.shortAudioPauses() {
			// FFmpeg may be stuck in its second read of the file, which is
			// known only later than this. The request must not fail before.
			lease, err = session.WaitForOpenSegmentContext(ctx, segmentName, shortAudioWarmupTimeout)
		}
		if !errors.Is(err, ErrSegmentNotFound) {
			return lease, err
		}
		decisionLogger.InfoContext(ctx, "transcode segment wait timeout")
	}

	// Past the media's end (FFmpeg finished there, perhaps during the wait)
	// the segment never comes: end the stream, never restart.
	if session.pastEndOfStream(segNum) {
		return nil, pastEndOfStreamError(segNum)
	}

	// If the segment is still missing (timed out, or outside the active encode
	// range), either restart at the exact manifest-derived timeline position or
	// return ErrSegmentNotFound for copy-mode segments outside the current
	// manifest window. A request that was only to wait may restart FFmpeg when a
	// run was dropped meanwhile, but only in place of that run, and only if that
	// run was about to write the segment (see startInPlaceOf).
	droppedBefore := dropped
	dropped = session.lastDroppedAudioRead()
	if !decision.RestartOnTimeout && dropped == droppedBefore || opts.Restart == nil {
		return nil, err
	}

	runRestart := func(ctx context.Context) (SegmentRecoveryTarget, bool, error) {
		target, ok, err := opts.Restart(ctx, segNum, decision.Progress.GenerationStartedAt)
		// A restart skipped because the request ended is not a failure.
		if err != nil && !errors.Is(err, ErrManifestNotReady) && !errors.Is(err, ErrPastEndOfStream) && !errors.Is(err, ctx.Err()) {
			logSegmentRestartError(ctx, baseLogger, opts.Component, err)
		}
		return target, ok, err
	}
	restart := func(ctx context.Context) (SegmentRecoveryTarget, bool, error) {
		if err := ctx.Err(); err != nil {
			return SegmentRecoveryTarget{}, false, err
		}
		// A padded run can fail even after a seek enters the callback.
		// Let the caller leave the lock wait in either order, without
		// changing an ordinary seek's target or generation.
		if ctx.Done() == nil || droppedRunOf(ctx) == nil && decision.Progress.soundRead == nil {
			return runRestart(ctx)
		}
		// The lifecycle lock may be busy, and a restart that has acquired it
		// must run to completion. Keep the request cancelable in both cases.
		// Pass its context through so a queued restart can still be skipped.
		type result struct {
			target SegmentRecoveryTarget
			ok     bool
			err    error
		}
		done := make(chan result, 1)
		go func() {
			target, ok, err := runRestart(ctx)
			done <- result{target, ok, err}
		}()
		select {
		case r := <-done:
			return r.target, r.ok, r.err
		case <-ctx.Done():
			return SegmentRecoveryTarget{}, false, ctx.Err()
		}
	}
	restartCtx := ctx
	if !decision.RestartOnTimeout {
		restartCtx = withDroppedRun(ctx, dropped)
	}
	target, ok, restartErr := restart(restartCtx)
	if restartErr != nil {
		return nil, restartErr
	}
	if !ok {
		// Copy-mode with an unresolved seek target (ok=false, no error) means
		// the manifest can't place this segment yet. Don't restart at a
		// fabricated position; surface ErrSegmentNotFound so the client retries
		// while the session keeps producing manifest.
		if session.IsCopyVideo() {
			session.noteUnplacedSegment(segNum)
			return nil, ErrSegmentNotFound
		}
		return nil, err
	}

	if target.Joined {
		decisionLogger.InfoContext(ctx, "transcode segment joins restarted run")
	} else {
		logSegmentSeekRestart(ctx, decisionLogger, opts.Component, target)
	}

	// Throttler + exit monitor re-arm via the session's restart hook.
	lease, err = session.WaitForOpenSegmentContext(ctx, segmentName, postRestartSegmentWaitTimeout)
	if again := session.lastDroppedAudioRead(); errors.Is(err, ErrSegmentNotFound) && again != dropped {
		// The run waited for could not read the short audio. The next one
		// leaves the silence out, so it cannot fail that way: one more restart
		// is enough. Another request may have made it already.
		if _, ok, restartErr := restart(withDroppedRun(ctx, again)); restartErr != nil {
			return nil, restartErr
		} else if !ok {
			return nil, err
		}
		lease, err = session.WaitForOpenSegmentContext(ctx, segmentName, postRestartSegmentWaitTimeout)
	}
	if errors.Is(err, ErrSegmentNotFound) && session.pastEndOfStream(segNum) {
		// The restart started past the media's end, read nothing and
		// finished: a seek into the playlist's tail before any FFmpeg of the
		// session had reached the end.
		return nil, pastEndOfStreamError(segNum)
	}
	if err == nil && opts.CopyLookaheadTimeout > 0 && session.IsCopyVideo() {
		// Copy-mode seeks can resume as soon as the target segment exists, but
		// that sometimes leaves the player one segment away from stalling while
		// FFmpeg catches up. Briefly wait for a single lookahead fragment when
		// available so the first resumed playback window is less brittle.
		suffix := filepath.Ext(segmentName)
		if opts.SegmentNumberName != "" && strings.HasPrefix(segmentName, opts.SegmentNumberName) {
			suffix = strings.TrimPrefix(segmentName, opts.SegmentNumberName)
		}
		nextSegmentName := fmt.Sprintf("seg_%05d%s", segNum+1, suffix)
		if nextSegment, nextErr := session.WaitForOpenSegmentContext(ctx, nextSegmentName, opts.CopyLookaheadTimeout); nextErr == nil {
			_ = nextSegment.Close()
		}
	}
	return lease, err
}

func segmentRecoveryBaseLogger(opts SegmentRecoveryOptions, segmentName string) *slog.Logger {
	logger := slog.Default().With(
		"component", opts.Component,
		"segment", segmentName,
	)
	if opts.PlaySession != "" {
		logger = logger.With("play_session", opts.PlaySession)
	}
	playbackSessionID := opts.SessionID
	if opts.PlaybackSessionID != "" {
		playbackSessionID = opts.PlaybackSessionID
	}
	return logger.With(
		"session", opts.SessionID,
		"playback_session_id", playbackSessionID,
	)
}

func logSegmentRestartError(ctx context.Context, logger *slog.Logger, component string, restartErr error) {
	if component == segmentRecoveryNodeComponent {
		logger.ErrorContext(ctx, "restart transcode node at missing segment", "error", restartErr)
		return
	}
	logger.ErrorContext(ctx, "restart transcode at missing segment", "error", restartErr)
}

func logSegmentSeekRestart(ctx context.Context, logger *slog.Logger, component string, target SegmentRecoveryTarget) {
	if component == segmentRecoveryNodeComponent {
		logger.InfoContext(ctx, "transcode node seek restart",
			"seek_seconds", target.SeekSeconds,
			"stream_origin_seconds", target.StreamOriginSeconds,
			"resolved_start_segment", target.StartSegmentNumber,
		)
		return
	}
	logger.InfoContext(ctx, "transcode seek restart",
		"seek_seconds", target.SeekSeconds,
		"stream_origin_seconds", target.StreamOriginSeconds,
		"resolved_start_segment", target.StartSegmentNumber,
	)
}
