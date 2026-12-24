package handlers

import (
	"context"
	"errors"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// What the handlers do with a control-only copy (playback.Session.ControlOnly).
// The play is always recorded from its stored attempt, as on a server that holds
// no copy: the copy can have missed replans and reports that reached the server
// playing the session.

// restoreForControlV3 registers a control-only copy of a live session for its
// owner's control ticket or handshake and reports whether this server now holds
// the session. The caller checks the attempt again before it admits anyone.
func (h *PlaybackHandler) restoreForControlV3(ctx context.Context, sessionID string, userID int) (bool, error) {
	if h.StreamDeny.Denied(ctx, sessionID) {
		return false, nil
	}
	card, record, err := ownedSessionRecipeV3(ctx, h.SessionRecipeStore, h.PlanStoreV3, sessionID, userID)
	// A Watch Party episode still being prepared is not playing yet.
	if err != nil || card == nil || card.PreparingParty {
		return false, err
	}
	proxied := card.RoutingEgress == string(noderouting.EgressProxy)
	return h.tm.RestoreForControl(ctx, *card, userID, record.LastSample, proxied), nil
}

// holdsControlOnly reports whether this server holds a control-only copy.
func (h *PlaybackHandler) holdsControlOnly(sessionID string) bool {
	session, err := playback.ControllableSession(h.sessionMgr, sessionID)
	return err == nil && session.ControlOnly
}

// dropControlOnly forgets this server's control-only copy of an ended play.
func (h *PlaybackHandler) dropControlOnly(sessionID string) {
	if m, ok := h.sessionMgr.(interface{ DropControlOnly(sessionID string) }); ok {
		m.DropControlOnly(sessionID)
	}
}

// updateControlOnly shows an accepted progress sample on the control-only copy
// this server may hold. The caller persists the sample from the attempt.
func (h *PlaybackHandler) updateControlOnly(ctx context.Context, sessionID string, sample playback.ProgressSampleV3) {
	before, err := playback.ControllableSession(h.sessionMgr, sessionID)
	m, ok := h.sessionMgr.(interface {
		UpdateProgressSample(string, playback.ProgressSampleV3) error
	})
	if err != nil || !ok || !before.ControlOnly || m.UpdateProgressSample(sessionID, sample) != nil {
		return
	}
	if after, err := playback.ControllableSession(h.sessionMgr, sessionID); err == nil {
		h.syncSessionsOnPauseChange(ctx, before.IsPaused, after.IsPaused)
	}
}

// endControlOnlyAsAdmin ends the play after its player confirmed an
// administrator's stop on the control connection of a control-only copy.
func (h *PlaybackHandler) endControlOnlyAsAdmin(ctx context.Context, sessionID string) {
	if err := h.endSessionAsAdmin(ctx, sessionID); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.ErrorContext(ctx, "failed to stop playback after realtime completion", "component", "api",
			"session", sessionID, "playback_session_id", sessionID, "error", err)
	}
	h.syncSessionsNow(ctx, "stop")
}

// recordStalledControlOnly records the end of a play the shared store ended for
// lack of progress while this server held only a control-only copy. When the
// attempt can't be read or claimed, the lifecycle sweep finishes it.
func (h *PlaybackHandler) recordStalledControlOnly(ctx context.Context, session *playback.Session) {
	if !session.ExpiredStalled {
		return
	}
	if claim := claimNativeEnd(ctx, h.PlanStoreV3, h.StreamDeny, session.ID, stalledStopID(session.ID)); claim.leased() {
		h.FinishOtherEnd(ctx, claim, session.ID)
	}
}
