package handlers

import (
	"context"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// scrobblePauseChange tells the watch provider about the pause or resume an
// accepted sample made. The attempt row decides that it is one, not a copy of the
// session: any server can receive the report, whether it plays the session, holds
// a control-only copy or holds nothing. A pause or resume an administrator asked
// for is told the same way, by the report the player makes of it.
func (h *PlaybackHandler) scrobblePauseChange(ctx context.Context, record *playback.AttemptRecordV3, sample playback.ProgressSampleV3) {
	// A start still queued here must reach the provider first. It then tells the
	// provider of a pause accepted meanwhile (scrobblePauseAfterStart).
	if h.WatchScrobbler == nil || h.playbackStartUntold(record.SessionID) {
		return
	}
	// The change is reported once, so a client that hangs up must not lose it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	h.sendPauseChange(ctx, record, sample)
}

// scrobblePauseAfterStart repeats to the watch provider the pause a play is in,
// after its start was sent. The pause can have been accepted, here or on another
// server, before the provider heard of the start, which would leave it playing.
func (h *PlaybackHandler) scrobblePauseAfterStart(ctx context.Context, sessionID string) {
	if h.WatchScrobbler == nil {
		return
	}
	record, err := h.realtimeProgressAttempt(ctx, sessionID)
	if err != nil || record == nil || record.LastSample == nil || !record.LastSample.IsPaused {
		return
	}
	sample := *record.LastSample
	sample.Sequence = record.PauseSequence
	h.sendPauseChange(ctx, record, sample)
}

// sendPauseChange sends the event of sample, which changed the pause state. It is
// built from the attempt alone: a copy held here can predate a replan.
func (h *PlaybackHandler) sendPauseChange(ctx context.Context, record *playback.AttemptRecordV3, sample playback.ProgressSampleV3) {
	sess, err := h.attemptSessionV2(ctx, record, sample.Position, sample.IsPaused)
	if err != nil || sess.DisableProgressPersistence {
		return
	}
	file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(sess), sess.MediaFileID)
	if err != nil || file == nil {
		return
	}
	event, ok := h.sessionScrobbleEvent(ctx, sess, file)
	if !ok {
		return
	}
	owner, err := h.playbackHistory(ctx, sess)
	if err != nil || !owner.Writer {
		return
	}
	if owner.ViewingID != "" {
		event.PlaybackSessionID = owner.ViewingID
	}
	// Last, because any server can end the play or accept a newer report during
	// the reads above. The lock keeps a newer change on this server from reaching
	// the provider between the check and the send.
	unlock := h.progressSideEffectLock(sess.ID)
	defer unlock()
	if !h.pauseChangeStands(ctx, sess.ID, sample) {
		return
	}
	if sample.IsPaused {
		err = h.WatchScrobbler.ScrobblePause(ctx, event)
	} else {
		err = h.WatchScrobbler.ScrobbleStart(ctx, event)
	}
	if err != nil {
		slog.WarnContext(ctx, "failed to queue watch provider pause or resume scrobble", "component", "api",
			"session", sess.ID, "playback_session_id", sess.ID, "paused", sample.IsPaused, "error", err)
	}
}

// pauseChangeStands reports whether a native play goes on and sample is still its
// latest pause or resume; a newer one has its own event. The end of a play stops
// the attempt and writes the deny marker, in either order, before it tells the
// watch provider, and the stop can fail to be written, so both are read. Nothing
// is sent for an attempt that cannot be read.
func (h *PlaybackHandler) pauseChangeStands(ctx context.Context, sessionID string, sample playback.ProgressSampleV3) bool {
	attempt, err := h.realtimeProgressAttempt(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "skipped a watch provider pause or resume: could not read the playback attempt", "component", "api",
			"session", sessionID, "playback_session_id", sessionID, "error", err)
		return false
	}
	if attempt == nil || attempt.StoppedAt != nil || attempt.LastSample == nil || attempt.LastSample.IsPaused != sample.IsPaused {
		return false
	}
	// A server too old to store the sequence leaves only the state to go by.
	if attempt.PauseSequence != 0 && attempt.PauseSequence != sample.Sequence {
		return false
	}
	return !h.playRevoked(ctx, sessionID)
}

// startStands reports whether a play has not ended, on any server, before the
// watch provider hears of its start. A start is sent when that cannot be read.
func (h *PlaybackHandler) startStands(ctx context.Context, sessionID string) bool {
	attempt, err := h.realtimeProgressAttempt(ctx, sessionID)
	if err == nil && attempt != nil && attempt.StoppedAt != nil {
		return false
	}
	return !h.playRevoked(ctx, sessionID)
}

// playRevoked reads the deny marker past its cache, which can lag a stop.
func (h *PlaybackHandler) playRevoked(ctx context.Context, sessionID string) bool {
	denied, err := h.StreamDeny.Lookup(ctx, sessionID)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "could not read the stream deny marker before a watch provider event", "component", "api",
			"session", sessionID, "playback_session_id", sessionID, "error", err)
	}
	return denied
}
