package handlers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	evt "github.com/Silo-Server/silo-server/internal/events"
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
	return h.tm.RestoreForControl(ctx, *card, userID, record.LastSample), nil
}

// controlOnlyIDs is the ids of this server's control-only copies.
func (h *PlaybackHandler) controlOnlyIDs() []string {
	m, ok := h.sessionMgr.(interface{ ControllableSessions() []*playback.Session })
	if !ok {
		return nil
	}
	var ids []string
	for _, s := range m.ControllableSessions() {
		if s.ControlOnly {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// dropControlOnly forgets this server's control-only copy of an ended play.
func (h *PlaybackHandler) dropControlOnly(sessionID string) {
	if m, ok := h.sessionMgr.(interface{ DropControlOnly(sessionID string) }); ok {
		m.DropControlOnly(sessionID)
	}
}

// updateControlOnly keeps the position and pause state of the control-only copy
// this server may hold. The caller persists the sample from the attempt.
func (h *PlaybackHandler) updateControlOnly(sessionID string, sample playback.ProgressSampleV3) {
	if m, ok := h.sessionMgr.(interface {
		UpdateProgressSample(string, playback.ProgressSampleV3) error
	}); ok {
		_ = m.UpdateProgressSample(sessionID, sample) // not found: no copy is held
	}
}

// dropEndedControlOnly forgets this server's control-only copy of a play that
// another server ended, before the lifecycle sweep would.
func (h *PlaybackHandler) dropEndedControlOnly(ctx context.Context, sessionID string) {
	session, err := playback.ControllableSession(h.sessionMgr, sessionID)
	if err != nil || session == nil || !session.ControlOnly || h.PlanStoreV3 == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, realtimeReceiptReadBudget)
	defer cancel()
	attempt, err := h.PlanStoreV3.GetAttemptIdentity(ctx, sessionID)
	if errors.Is(err, playback.ErrSessionNotFound) || err == nil && attempt != nil && attempt.Stopped {
		h.dropControlOnly(sessionID)
	}
}

// followControlConnection makes the session state match the hub, which alone
// knows whether the session's current connection said hello, and reports whether
// it changed. Call it after every change to the connection. Whichever of two
// racing calls writes last reads the hub again, so the state it leaves is right.
func (h *PlaybackHandler) followControlConnection(sessionID string) bool {
	changed := false
	for {
		ready := h.RealtimeHub.Ready(sessionID)
		changed = h.setRealtimeConnectionState(sessionID, ready) || changed
		if h.RealtimeHub.Ready(sessionID) == ready {
			return changed
		}
	}
}

// controlConnectionRecorded tells open administrator views to read the session
// list again once Redis shows a changed control connection. A session this server
// plays needs it only when the connection is gone: its live row shows an open one,
// and the sync that wrote the row announced it.
func (h *PlaybackHandler) controlConnectionRecorded(sessionID string, connected bool) {
	session, err := playback.ControllableSession(h.sessionMgr, sessionID)
	if h.EventsHub == nil || connected && err == nil && session != nil && !session.ControlOnly {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.EventsHub.PublishJSON(ctx, evt.ChannelSessions, "sessions.replaced", nil, evt.PublishOptions{AdminOnly: true}); err != nil {
			slog.WarnContext(ctx, "failed to publish a control connection change", "component", "api",
				"session", sessionID, "playback_session_id", sessionID, "error", err)
		}
	}()
}

// endUnplayedHereAsAdmin ends a play whose player confirmed an administrator's
// stop on a server that does not play it. The confirmation canceled the command's
// fallback, so the play ends whatever became of the control-only copy since: an
// idle one is dropped, and a media request replaces it. The end takes effect at
// once; only its history waits for an earlier pause or resume.
func (h *PlaybackHandler) endUnplayedHereAsAdmin(ctx context.Context, sessionID string) {
	h.StreamDeny.Deny(ctx, sessionID)
	h.dropControlOnly(sessionID)
	if store, ok := h.PlanStoreV3.(playback.ProgressStoreV3); ok {
		stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _, err := store.StopAttempt(stopCtx, sessionID, adminStopID(sessionID), nil)
		cancel()
		if err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
			// endSessionAsAdmin tries again.
			slog.WarnContext(ctx, "failed to stop playback attempt after realtime completion", "component", "api",
				"session", sessionID, "playback_session_id", sessionID, "error", err)
		}
	}
	h.runRealtimeResult(sessionID, false, func() {
		if err := h.endSessionAsAdmin(ctx, sessionID); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
			slog.ErrorContext(ctx, "failed to stop playback after realtime completion", "component", "api",
				"session", sessionID, "playback_session_id", sessionID, "error", err)
		}
		h.syncSessionsNow(ctx, "stop")
	})
}

// fillPlaybackControl marks the sessions whose control connection the live rows
// do not show: a row knows only the connection of the server that plays its
// session, and a play no server holds has no live row.
func (l *PlaybackSessionsLoader) fillPlaybackControl(ctx context.Context, sessions []playbackSessionRow) {
	var ids []string
	for i := range sessions {
		if !sessions[i].HasPlaybackControl {
			ids = append(ids, sessions[i].SessionID)
		}
	}
	if l.ConnectedPlayers == nil || len(ids) == 0 {
		return
	}
	connected := l.ConnectedPlayers(ctx, ids)
	for i := range sessions {
		sessions[i].HasPlaybackControl = sessions[i].HasPlaybackControl || connected[sessions[i].SessionID]
	}
}
