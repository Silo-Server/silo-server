package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

// nativeEndClaim is one caller's hold on ending a session: the attempt row
// stopped under the end's stop id, and the claim to run its writers.
//
// Every way a native session ends (a stop, an expiry, an abort, an
// administrator) can race another on the same or another replica. The first
// stop wins the row, and only the caller holding the finalization lease runs
// the writers that are not idempotent: watch history, scrobbles, the admin
// log. A caller that loses tears down only what it holds locally.
type nativeEndClaim struct {
	store   playback.ProgressStoreV3
	record  *playback.AttemptRecordV3
	receipt playback.StopReceiptV3
	// owned: this caller runs the end's writers. A session without an
	// attempt row (an unsequenced bridge play, or a store that keeps none)
	// cannot be arbitrated, so its caller owns its end as before.
	owned bool
	// uncertain: stopping the attempt failed, and the stop may still have
	// committed. A failed read changes nothing, so its caller owns the end
	// as it would without an attempt row.
	uncertain bool
	// unread: the attempt could not be read, so whether an earlier end won
	// its row is unknown.
	unread bool
	// earlierStopID is the stop id of an end that won the row before this
	// caller and that another caller finished or is finishing; this caller
	// holds nothing of it.
	earlierStopID string
}

// sharedPlanStore is a plan store every API server shares, with the progress
// each of them saves.
type sharedPlanStore interface {
	playback.PlanStoreV3
	playback.SharedProgressStore
}

// UseSharedPlanStore makes store the handler's plan store, and the one that
// decides whether a play this server sees as stalled ends on every server.
func (h *PlaybackHandler) UseSharedPlanStore(store sharedPlanStore) {
	h.PlanStoreV3 = store
	if manager, ok := h.sessionMgr.(sharedProgressUser); ok {
		manager.SetSharedProgress(store, stalledStopID)
	}
}

type sharedProgressUser interface {
	SetSharedProgress(store playback.SharedProgressStore, stopID func(sessionID string) string)
}

// The session manager is probed at run time; without this, a renamed method
// would leave each server ending plays from its own copy without a sign.
var _ sharedProgressUser = (*playback.SessionManager)(nil)

// claimNativeEnd denies the session's tokens everywhere, stops its attempt
// row under stopID, and claims the finalization of whichever stop won the
// row, so a winner that died before finishing is taken over here.
func claimNativeEnd(ctx context.Context, planStore playback.PlanStoreV3, deny *playback.StreamDeny, sessionID, stopID string) nativeEndClaim {
	return claimAdminEnd(ctx, planStore, deny, sessionID, stopID, playback.StopMetadata{})
}

// claimAdminEnd is claimNativeEnd recording meta when this end wins the row.
func claimAdminEnd(ctx context.Context, planStore playback.PlanStoreV3, deny *playback.StreamDeny, sessionID, stopID string, meta playback.StopMetadata) nativeEndClaim {
	claim := nativeEndClaim{owned: true}
	if sessionID == "" {
		return claim
	}
	deny.Deny(ctx, sessionID)
	store, ok := planStore.(playback.ProgressStoreV3)
	if !ok {
		return claim
	}
	record, err := planStore.GetAttempt(ctx, sessionID)
	if err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			slog.WarnContext(ctx, "failed to read playback attempt before ending it", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
			claim.unread = true
		}
		return claim
	}
	receipt, stopped, err := store.StopAttemptWithMetadata(ctx, sessionID, stopID, nil, meta)
	if err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			slog.WarnContext(ctx, "failed to stop playback attempt server-side", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
			claim.uncertain = true
		}
		return claim
	}
	if receipt.Finalized || !claimStopFinalization(ctx, store, sessionID, receipt.StopID) {
		if stopped {
			return nativeEndClaim{}
		}
		return nativeEndClaim{earlierStopID: receipt.StopID}
	}
	return nativeEndClaim{store: store, record: record, receipt: receipt, owned: true}
}

// providerNotice marks a finalization whose caller sends the stop's
// watch-provider event itself. Only the winning finalizer leaves a result.
type providerNotice struct {
	result *watchstate.PlaybackStopResult
}

type providerNoticeKey struct{}

func withProviderNoticeDeferred(ctx context.Context) (context.Context, *providerNotice) {
	notice := &providerNotice{}
	return context.WithValue(ctx, providerNoticeKey{}, notice), notice
}

// leaveProviderNotice reports whether ctx defers the provider event to the
// finalizer's caller, and records that this finalizer left it.
func leaveProviderNotice(ctx context.Context, result watchstate.PlaybackStopResult) bool {
	notice, _ := ctx.Value(providerNoticeKey{}).(*providerNotice)
	if notice == nil {
		return false
	}
	notice.result = &result
	return true
}

// claimStopFinalization claims a stopped attempt's finalization lease. A
// claim whose reply was lost may have committed, so an error is resolved by
// reading the receipt back: the lease this call asked for is unique to it.
// A claim it cannot confirm is not taken; its lease lapses and a later end
// or the replayed stop finalizes the attempt.
func claimStopFinalization(ctx context.Context, store playback.ProgressStoreV3, sessionID, stopID string) bool {
	// The store keeps microseconds, so compare the lease at that precision.
	lease := time.Now().Add(stopFinalizationLease).Truncate(time.Microsecond)
	var err error
	for range 3 {
		var claimed bool
		if claimed, err = store.ClaimStopFinalization(ctx, sessionID, lease); err == nil {
			return claimed
		}
		if receipt, _, readErr := store.StopAttempt(ctx, sessionID, stopID, nil); readErr == nil {
			return !receipt.Finalized && receipt.FinalizingUntil.Equal(lease)
		}
	}
	slog.WarnContext(ctx, "failed to claim playback stop finalization", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
	return false
}

// leased reports whether the claim holds the finalization lease, as opposed
// to owning the end by default because the store could not arbitrate it.
func (c nativeEndClaim) leased() bool {
	return c.store != nil
}

// ownEnd sends an interrupted stop or unplayed preparation through
// finishStop, so even an expiry or abort skips the unplayed session's writers.
func (c nativeEndClaim) ownEnd(stopID string) bool {
	return !c.receipt.Unplayed && (c.store == nil || c.receipt.StopID == stopID)
}

// FinishOtherEnd finalizes the earlier stop a claim took over, from the
// attempt row with that stop's reason and accepted sample: its watch and
// admin history and its provider event, as the stop's own finalizer would.
func (h *PlaybackHandler) FinishOtherEnd(ctx context.Context, claim nativeEndClaim, sessionID string) {
	historyID, err := h.finishStop(ctx, claim.record, sessionID, claim.receipt)
	if err != nil {
		slog.WarnContext(ctx, "failed to finish an earlier playback stop", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
		return
	}
	claim.finish(ctx, sessionID, historyID)
}

// finishStop runs the winning stop's writers from the live session or,
// when no copy is held here, one reconstructed from the attempt.
func (h *PlaybackHandler) finishStop(ctx context.Context, record *playback.AttemptRecordV3, sessionID string, receipt playback.StopReceiptV3) (string, error) {
	if receipt.Unplayed {
		return "", h.discardPartyPreparation(ctx, sessionID)
	}
	if record != nil && record.NormalizedRequest.WatchPartyPreparation != nil {
		h.releaseLocalPreparation(sessionID)
	}
	end := endForStop(sessionID, receipt)
	accepted := receipt.Accepted
	ctx = h.withNativeStop(ctx, record, sessionID, receipt)
	h.StreamDeny.Deny(ctx, sessionID)
	position, paused := 0.0, false
	if accepted != nil {
		position, paused = accepted.Position, accepted.IsPaused
	}
	if session, err := h.sessionMgr.GetSession(sessionID); err == nil && session != nil {
		result, err := h.stopPlaybackSessionWithResult(ctx, session, end, &receipt)
		if err == nil {
			return result.HistoryID, result.WatchStateErr
		}
		if !errors.Is(err, playback.ErrSessionNotFound) {
			return "", err
		}
		// Lost the race with another stop of the live session; fall through to
		// the row-synthesized writer so the final sample is still recorded.
	}
	h.dropControlOnly(sessionID)
	// No copy here to finalize: the copy on another replica, if any, finds
	// the attempt stopped and is dropped without history, so the admin log
	// is written from the attempt row and the live row that copy synced.
	// Re-read the attempt after StopAttempt sealed it: another replica may have
	// committed a replan between ownedAttemptV2 and StopAttempt, and stop
	// finalization must record the final committed plan rather than the earlier
	// snapshot.
	if h.PlanStoreV3 != nil {
		if latest, err := h.PlanStoreV3.GetAttempt(ctx, sessionID); err == nil && latest != nil {
			record = latest
		}
	}
	if accepted == nil {
		position = playback.PositionUnknown
	}
	session, err := h.attemptSessionV2(ctx, record, position, paused)
	if err != nil {
		// Retried like a failed history write.
		return "", err
	}
	carried := endWatch(ctx)
	session.Watch = carried
	fromLiveRow := h.fillDetachedSession(ctx, session, record.CreatedAt)
	fromRemovedCopy := carried.Measured && session.Watch.Until.Equal(carried.Until)
	if accepted != nil && (accepted.Sequence > record.LastSequence || !fromRemovedCopy) {
		// The latest accepted sample: the stop's own, or, when the
		// measurement was restored from the last save rather than handed
		// over by the copy this end removed, progress accepted since that
		// save. Progress does not trigger a save, so the saved measurement
		// can predate it. A sample it already holds credits nothing.
		observeEndSample(session, time.Now())
	}
	if record.CurrentPlanID != "" {
		// The attempt holds the plan and frozen recipe the last replan
		// committed. The live row can be gone after a restart, leaving only
		// where the play started.
		applyAttemptPlanFacts(session, record, fromLiveRow)
	}
	result := h.recordStopHistory(ctx, session, end)
	if result.WatchStateErr != nil {
		return "", result.WatchStateErr
	}
	// The copy on another replica is dropped without telling providers, so
	// the end recorded here does, unless its caller tells them itself.
	if !leaveProviderNotice(ctx, result) {
		h.notifyStoppedSession(ctx, session, result, end.Reason)
	}
	return result.HistoryID, nil
}

// applyAccepted moves a session snapshot to the final sample its attempt
// accepted, which can be newer than the snapshot.
func (c nativeEndClaim) applyAccepted(session *playback.Session) {
	if c.store != nil {
		session.PreparingParty = c.receipt.Unplayed
	}
	if c.store != nil && c.receipt.Accepted != nil {
		session.Position, session.IsPaused = c.receipt.Accepted.Position, c.receipt.Accepted.IsPaused
	}
}

// end is the end of the stop that won the row, which can be an earlier one
// than own, the end this caller was making. Without a row to arbitrate it is
// own; when the row could not be read or stopped, the winner is unknown and
// own's cause and note are left out.
func (c nativeEndClaim) end(sessionID string, own playbackEnd) playbackEnd {
	if c.store != nil {
		return endForStop(sessionID, c.receipt)
	}
	if c.unread || c.uncertain {
		own.StopMetadata = playback.StopMetadata{}
	}
	return own
}

// finish records the end's receipt as finalized, with the watch-history row
// the writers made, so later stops replay it.
func (c nativeEndClaim) finish(ctx context.Context, sessionID, historyID string) {
	if c.store == nil {
		return
	}
	receipt := c.receipt
	receipt.Finalized = true
	receipt.FinalizingUntil = time.Time{}
	if historyID != "" {
		receipt.HistoryID = historyID
	}
	if err := c.store.RecordStopReceipt(ctx, sessionID, receipt); err != nil {
		slog.WarnContext(ctx, "failed to record server-side playback stop receipt", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
	}
}

// compatAdminEnder is probed for on the session manager at run time, so a
// manager without it would leave Jellyfin plays running after an
// administrator's end without a sign. The assertion fails the build if the
// production manager stops providing it.
type compatAdminEnder interface {
	EndCompatPlayAsAdmin(ctx context.Context, sessionID string) bool
}

var _ compatAdminEnder = (*playback.SessionManager)(nil)

// endSessionAsAdmin ends a session an administrator stopped or terminated,
// or whose command the player never confirmed. The attempt row is stopped
// under the administrator's stop id first, so progress and replan answer 410
// on every replica, and only the caller that owns the end writes its
// history: from this replica's live copy, or from the attempt row when
// another replica holds the copy. A session another stop already ended only
// loses this replica's copy. ErrSessionNotFound means there was nothing here
// to end; ErrSessionEndedByAdmin, which wraps it, means there was nothing
// here because the server already ended it for an administrator (the
// attempt row carries adminStopID). A copy still live here is ended either
// way, so its player is told.
//
// A Jellyfin play has no attempt row: its own routing row is what lets any
// replica rebuild the session. For a play the server transcodes or remuxes,
// the Jellyfin surface retires that row before the session is stopped,
// whether or not this replica holds the session; a direct play keeps its
// row. When the surface ended a play whose session another replica holds,
// the end took effect and is not reported as an unknown session; it is
// recorded here in full (recordRemoteCompatEnd).
func (h *PlaybackHandler) endSessionAsAdmin(ctx context.Context, sessionID string, meta playback.StopMetadata) error {
	claim := claimAdminEnd(ctx, h.PlanStoreV3, h.StreamDeny, sessionID, adminStopID(sessionID), meta)
	defer h.forgetProgressSideEffectLock(sessionID)
	compat, _ := h.sessionMgr.(compatAdminEnder)
	compatEnded := compat != nil && compat.EndCompatPlayAsAdmin(ctx, sessionID)
	switch {
	case claim.store != nil:
		historyID, err := h.finishStop(ctx, claim.record, sessionID, claim.receipt)
		if err != nil {
			// The teardown failed before the writers ran: leave the end
			// unfinalized, so its lease lapses and a retry can finish it.
			return err
		}
		claim.finish(ctx, sessionID, historyID)
		return nil
	case claim.owned:
		end := claim.end(sessionID, playbackEnd{Reason: PlaybackEndTerminated, StopMetadata: meta})
		err := h.stopPlaybackSessionByID(ctx, sessionID, end)
		if compatEnded && errors.Is(err, playback.ErrSessionNotFound) {
			h.recordRemoteCompatEnd(context.WithoutCancel(ctx), sessionID, end)
			return nil
		}
		return err
	default:
		err := h.dropLiveSessionByID(ctx, sessionID)
		if errors.Is(err, playback.ErrSessionNotFound) && claim.earlierStopID == adminStopID(sessionID) {
			return ErrSessionEndedByAdmin
		}
		return err
	}
}

// recordRemoteCompatEnd records an administrator's end of a Jellyfin play
// another replica holds, from the shared facts: its history, watch history and
// provider event, as a client's stop that reaches this replica would. The
// holder finds the recorded end when it reaps its copy, and only drops it.
func (h *PlaybackHandler) recordRemoteCompatEnd(ctx context.Context, sessionID string, end playbackEnd) {
	session := &playback.Session{ID: sessionID, IsJellyfinCompat: true}
	h.fillFromSharedFacts(ctx, session)
	if session.UserID == 0 {
		return // nothing left that says whose play it was
	}
	h.recordStoppedSession(ctx, session, end)
}

// fillFromSharedFacts completes a Jellyfin session whose progress, if any,
// another replica's copy saw: its position is the one that copy last synced.
// Like compatDetachedSnapshot, it keeps the play out of watch history and
// from providers unless the play is known to keep its progress.
func (h *PlaybackHandler) fillFromSharedFacts(ctx context.Context, session *playback.Session) {
	session.Position = playback.PositionUnknown
	h.fillDetachedSession(ctx, session, time.Time{})
	if !h.keepsProgress(ctx, session.ID) {
		session.DisableProgressPersistence = true
	}
}

// progressPolicyReader reads the progress policy a session started with
// (PGPlaybackAdminStore.SessionKeepsProgress).
type progressPolicyReader interface {
	SessionKeepsProgress(ctx context.Context, sessionID string) (bool, error)
}

var _ progressPolicyReader = (*PGPlaybackAdminStore)(nil)

func (h *PlaybackHandler) keepsProgress(ctx context.Context, sessionID string) bool {
	reader, ok := h.AdminStore.(progressPolicyReader)
	if !ok {
		return false
	}
	keeps, err := reader.SessionKeepsProgress(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "failed to read a session's progress policy", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
	}
	return err == nil && keeps
}

// ErrSessionEndedByAdmin means the server already ended the session for an
// administrator: its attempt row was stopped under adminStopID. It wraps
// playback.ErrSessionNotFound, so a caller that only needs to know the
// session is gone treats it as such.
var ErrSessionEndedByAdmin = fmt.Errorf("%w: already ended by an administrator", playback.ErrSessionNotFound)
