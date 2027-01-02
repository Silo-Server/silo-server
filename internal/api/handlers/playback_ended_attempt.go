package handlers

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// expiredStopID is the server-minted stop identity recorded on the attempt
// row when the liveness reaper ends a session.
func expiredStopID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo-expired:"+sessionID)).String()
}

// abortStopID is the server-minted stop id of an attempt the server
// abandoned: its media went missing, or a replacement transport failed.
func abortStopID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo-abort:"+sessionID)).String()
}

// adminStopID is the server-minted stop id of an attempt an administrator
// ended. Progress and replan for such an attempt answer 410
// playback_session_ended, so the player exits instead of starting a fresh
// session the way it recovers from an expiry or a server restart.
func adminStopID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo-admin-stop:"+sessionID)).String()
}

// pausedTimeoutStopID is the server-minted stop id of an attempt the server
// ended because it stayed paused past the administrator's timeout. It ends
// as expired, but its requests answer 410 so the player leaves instead of
// starting over: playback_session_paused_timeout for an attempt that
// advertised paused_timeout_v1, playback_session_ended otherwise.
func pausedTimeoutStopID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo-paused-timeout:"+sessionID)).String()
}

// stalledStopID is the server-minted stop id of an attempt the server ended
// because it made no playback progress for playback.NoProgressSessionGrace.
// It ends as expired, but its requests answer 410 playback_session_ended so
// the player leaves instead of starting over: a player that stopped making
// progress would only get stuck again.
func stalledStopID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo-stalled:"+sessionID)).String()
}

// leftBehindStopID is the server-minted stop id of a paused attempt its
// device left behind (playback.LeftBehindSQL). It ends as expired and its
// requests answer the 404 that lets a player that was only suspended start
// over, as after an idle expiry. Its own id tells other servers to drop their
// copies.
func leftBehindStopID(sessionID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo-left-behind:"+sessionID)).String()
}

// endReasonForStop is the end reason a winning stop id records: the
// server-minted ids name who ended the attempt, and any other id is the
// client's own stop.
func endReasonForStop(sessionID, stopID string) PlaybackEndReason {
	switch stopID {
	case adminStopID(sessionID):
		return PlaybackEndTerminated
	case expiredStopID(sessionID), pausedTimeoutStopID(sessionID), leftBehindStopID(sessionID), stalledStopID(sessionID):
		return PlaybackEndExpired
	case abortStopID(sessionID):
		return PlaybackEndAborted
	default:
		return PlaybackEndStopped
	}
}

// receiptEndReason is endReasonForStop for the stop that won the attempt. A
// client stop that won while an administrator's stop was pending is the player
// carrying that stop out, so it records the administrator's end.
func receiptEndReason(sessionID string, receipt playback.StopReceiptV3) PlaybackEndReason {
	reason := endReasonForStop(sessionID, receipt.StopID)
	if reason == PlaybackEndStopped && receipt.AdminStopRequested {
		return PlaybackEndTerminated
	}
	return reason
}

// serverStopID reports whether stopID is one the server mints for an end it
// makes itself.
func serverStopID(sessionID, stopID string) bool {
	return stopID == adminStopID(sessionID) || stopID == expiredStopID(sessionID) || stopID == abortStopID(sessionID) ||
		stopID == pausedTimeoutStopID(sessionID) || stopID == leftBehindStopID(sessionID) || stopID == stalledStopID(sessionID)
}

func attemptEndedByAdmin(record *playback.AttemptRecordV3) bool {
	return record != nil && record.StoppedAt != nil && record.SessionID != "" && record.StopID == adminStopID(record.SessionID)
}

// The reasons a 410 playback_session_ended carries, so a player can name who
// ended the play.
const (
	// PlaybackEndedReasonAdmin: an administrator ended it.
	PlaybackEndedReasonAdmin = "admin"
	// PlaybackEndedReasonNoProgress: the server ended it because it made no
	// playback progress (stalledStopID).
	PlaybackEndedReasonNoProgress = "no_progress"
)

func playbackSessionEndedByAdminError() *PlaybackOperationError {
	err := playbackOperationError(http.StatusGone, playbackSessionEndedErrorCode, "An administrator ended this playback session")
	err.Reason = PlaybackEndedReasonAdmin
	return err
}

// PlaybackCodeSessionPausedTimeout is the problem type for an attempt the
// server ended after it stayed paused too long, answered to a client that
// advertised paused_timeout_v1.
const PlaybackCodeSessionPausedTimeout = "playback_session_paused_timeout"

// pausedTimeoutEnd reports whether an attempt was ended by the paused
// timeout, and whether its client asked to be told so (paused_timeout_v1).
// The features are the attempt's durable ones, which a replan cannot change.
func pausedTimeoutEnd(sessionID, stopID string, clientFeatures []string) (ended, advertised bool) {
	if sessionID == "" || stopID != pausedTimeoutStopID(sessionID) {
		return false, false
	}
	return true, playback.HasFeatureV3(clientFeatures, playback.FeaturePausedTimeoutV3)
}

// pausedTimeoutError is the 410 for an attempt the paused timeout ended:
// its own problem type for a client that advertised paused_timeout_v1, and
// playback_session_ended, which every client already leaves on, otherwise.
func pausedTimeoutError(advertised bool) *PlaybackOperationError {
	if advertised {
		return playbackOperationError(http.StatusGone, PlaybackCodeSessionPausedTimeout, "Playback stopped because it was paused for too long.")
	}
	return playbackOperationError(http.StatusGone, playbackSessionEndedErrorCode, "Playback stopped because it was paused for too long")
}

// stalledEndError is the 410 for an attempt the server ended because it made
// no playback progress. It uses playback_session_ended, which every client
// already leaves on, with reason no_progress so a player can say why.
func stalledEndError() *PlaybackOperationError {
	err := playbackOperationError(http.StatusGone, playbackSessionEndedErrorCode, "Playback stopped because it made no progress")
	err.Reason = PlaybackEndedReasonNoProgress
	return err
}

// endedAttemptError is the 410 for a stopped attempt the client must not
// start over from (an administrator stop, the paused timeout, or no playback
// progress), or nil.
func endedAttemptError(record *playback.AttemptRecordV3) *PlaybackOperationError {
	if record == nil || record.StoppedAt == nil {
		return nil
	}
	return finalStopError(record.SessionID, record.StopID, record.NormalizedRequest.ClientFeatures)
}

// finalStopError is endedAttemptError for an attempt known to be stopped under
// stopID, so a caller holding only its identity applies the same rule.
func finalStopError(sessionID, stopID string, clientFeatures []string) *PlaybackOperationError {
	if sessionID != "" && stopID == adminStopID(sessionID) {
		return playbackSessionEndedByAdminError()
	}
	if ended, advertised := pausedTimeoutEnd(sessionID, stopID, clientFeatures); ended {
		return pausedTimeoutError(advertised)
	}
	if sessionID != "" && stopID == stalledStopID(sessionID) {
		return stalledEndError()
	}
	return nil
}

// stoppedAttemptError is the answer for a request on an attempt that is no
// longer live: 410 when an administrator, the paused timeout or the lack of
// playback progress ended it,
// otherwise the 404 that lets the client start over.
func (h *PlaybackHandler) stoppedAttemptError(ctx context.Context, sessionID string, record *playback.AttemptRecordV3) *PlaybackOperationError {
	if record == nil && h != nil && h.PlanStoreV3 != nil {
		record, _ = h.PlanStoreV3.GetAttempt(ctx, sessionID)
	}
	if err := endedAttemptError(record); err != nil {
		return err
	}
	return playbackSessionNotFoundOperationError()
}
