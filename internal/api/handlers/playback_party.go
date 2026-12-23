package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

const (
	partyCleanupTimeout = 5 * time.Second
	// partyPreparationSweepInterval paces StartPartyPreparationSweep while
	// there is something to sweep.
	partyPreparationSweepInterval = 2 * time.Second
)

// partyPreparationStore is separate from PlanStoreV3 so playback
// stores without a room coordinator cannot accidentally start preparations.
type partyPreparationStore interface {
	// PartyPreparationChanges reads just the state of the held sessions.
	PartyPreparationChanges(ctx context.Context, sessionIDs []string) ([]playback.PartyPreparationChange, error)
	// ActivateWatchPartyPreparation returns true to the single caller that
	// changed a pending attempt into a play. A concurrent stop also fences it.
	ActivateWatchPartyPreparation(ctx context.Context, roomID, sessionID string, revision int64, saveStart func(pgx.Tx) error) (bool, error)
	// CancelWatchPartyPreparations stops only pending attempts. Supply an exact
	// room and transition, or leave both empty to expire abandoned attempts.
	CancelWatchPartyPreparations(ctx context.Context, roomID, transitionID string, before time.Time) ([]string, error)
}

// Watch Sync stores each eligible submission in the same transaction as the
// playback start. Dispatch runs after commit and picks up interrupted work.
type partyStartScrobbler interface {
	QueuePartyStart(ctx context.Context, tx pgx.Tx, event watchsync.ScrobbleEvent) error
	DispatchPartyStarts(ctx context.Context, sessionID string) error
}

type partyRoomReader interface {
	Snapshot(context.Context, string, int, string) (watchtogether.Snapshot, error)
}

func preparationConflict() *PlaybackOperationError {
	return playbackOperationError(http.StatusConflict, "conflict", "The Watch Party preparation is no longer available.")
}

// Validate membership before opening a stream. A matching file alone cannot
// turn ordinary playback into an unreported session. Always use the room
// timeline even when the profile has watched further on its own.
func (h *PlaybackHandler) preparePartyStart(ctx context.Context, userID int, req *playback.StartRequestV3) (int64, error) {
	p := req.WatchPartyPreparation
	if p == nil {
		return 0, nil
	}
	if _, ok := h.PlanStoreV3.(partyPreparationStore); !ok || h.WatchPartyRooms == nil || p.RoomID == "" || p.TransitionID == "" {
		return 0, preparationConflict()
	}
	room, err := h.WatchPartyRooms.Snapshot(ctx, p.RoomID, userID, req.ProfileID)
	if err != nil || room.Phase != watchtogether.RoomPhasePlaying ||
		room.PlaybackState != watchtogether.RoomPlaybackStateWaiting ||
		room.SelectionRevision <= 0 || room.SelectedFileID == nil || *room.SelectedFileID != req.FileID ||
		room.UpNext == nil || room.UpNext.TransitionID != p.TransitionID ||
		!connectedPartyMember(room, userID, req.ProfileID) {
		return 0, preparationConflict()
	}
	req.AllowAlternateVersions = new(false)
	req.StartPosition = &room.AnchorPositionSeconds
	return room.SelectionRevision, nil
}

func connectedPartyMember(room watchtogether.Snapshot, userID int, profileID string) bool {
	for _, m := range room.Members {
		if m.Connected && m.UserID == userID && m.ProfileID == profileID {
			return true
		}
	}
	return false
}

func (h *PlaybackHandler) trackPartyPreparation(sessionID string) {
	h.partyPreparations.Store(sessionID, struct{}{})
	select {
	case h.partyPrepared <- struct{}{}:
	default: // The sweep has yet to act on the last one.
	}
}

// A stop may have committed while a worker was opening the transport. Check
// again after the attempt is visible to the cancellation callback. A slow
// viewer can finish loading after the rest of the room has started.
func (h *PlaybackHandler) registerPartyPreparation(ctx context.Context, record playback.AttemptRecordV3) error {
	p := record.NormalizedRequest.WatchPartyPreparation
	h.trackPartyPreparation(record.SessionID)
	room, err := h.WatchPartyRooms.Snapshot(ctx, p.RoomID, record.UserID, record.ProfileID)
	if err == nil && room.Phase == watchtogether.RoomPhasePlaying &&
		room.SelectionRevision == record.PartyPreparationRevision &&
		room.SelectedFileID != nil && *room.SelectedFileID == record.EffectiveMediaFileID &&
		(room.UpNext == nil || room.UpNext.TransitionID == p.TransitionID) &&
		connectedPartyMember(room, record.UserID, record.ProfileID) {
		return nil
	}
	// A single viewer disconnecting or replacing a device during setup must
	// not cancel the entire room's preparations. Abort just this attempt.
	h.abortPartyPreparation(ctx, record.SessionID)
	if err != nil {
		return playbackStoreOperationError()
	}
	return preparationConflict()
}

func (h *PlaybackHandler) abortPartyPreparation(ctx context.Context, sessionID string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), partyCleanupTimeout)
	defer cancel()
	if err := h.abortPlaybackSessionByID(cleanup, sessionID); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.WarnContext(cleanup, "failed to retire an interrupted preparation", "component", "api", "error", err)
	}
}

// ActivateWatchParty handles party_started from the room connection. A
// player's first advancing progress sample takes the same path if the
// socket notice was lost. The attempt row orders both against cancellation.
func (h *PlaybackHandler) ActivateWatchParty(ctx context.Context, roomID string, userID int, profileID, sessionID string) error {
	if err := validatePlaybackSessionID(sessionID); err != nil {
		return err
	}
	record, err := h.ownedAttemptV2(ctx, PlaybackCaller{UserID: userID, ProfileID: profileID}, sessionID)
	if err != nil {
		return err
	}
	if p := record.NormalizedRequest.WatchPartyPreparation; p == nil || p.RoomID != roomID || record.StoppedAt != nil {
		return preparationConflict()
	}
	if record.PartyPreparationRevision == 0 {
		return nil
	}
	return h.activatePartyAttempt(ctx, record)
}

var errPartyNotPlaying = errors.New("watch party has not started this session")

// An advancing sample can confirm the first frame if the socket notice was
// lost. The local stream may also still be held after another node accepted it.
func (h *PlaybackHandler) confirmPartyProgress(ctx context.Context, record *playback.AttemptRecordV3, command PlaybackProgressCommand) error {
	if record.PartyPreparationRevision == 0 {
		if record.NormalizedRequest.WatchPartyPreparation != nil {
			h.releaseLocalPreparation(record.SessionID)
		}
		return nil
	}
	if command.IsPaused || command.Position <= floatOrZeroHandlerV3(record.NormalizedRequest.StartPosition) {
		return errPartyNotPlaying
	}
	return h.activatePartyAttempt(ctx, record)
}

func (h *PlaybackHandler) activatePartyAttempt(ctx context.Context, record *playback.AttemptRecordV3) error {
	p := record.NormalizedRequest.WatchPartyPreparation
	store, ok := h.PlanStoreV3.(partyPreparationStore)
	if !ok || h.WatchPartyRooms == nil || p == nil {
		return preparationConflict()
	}
	room, err := h.WatchPartyRooms.Snapshot(ctx, p.RoomID, record.UserID, record.ProfileID)
	if err != nil {
		return playbackStoreOperationError()
	}
	if room.UpNext != nil || room.SelectionRevision != record.PartyPreparationRevision ||
		room.AttachedSessionID != record.SessionID || room.Phase != watchtogether.RoomPhasePlaying ||
		room.PlaybackState != watchtogether.RoomPlaybackStatePlaying ||
		room.SelectedFileID == nil || *room.SelectedFileID != record.EffectiveMediaFileID ||
		!connectedPartyMember(room, record.UserID, record.ProfileID) {
		return errPartyNotPlaying
	}
	if at, parseErr := time.Parse(time.RFC3339Nano, room.AnchorUpdatedAt); parseErr != nil || time.Now().Before(at) {
		return errPartyNotPlaying
	}
	file, err := h.loadFileByPreferredID(ctx, record.RequestedMediaFileID, record.EffectiveMediaFileID)
	if err != nil || file == nil {
		return playbackStoreOperationError()
	}
	session, err := h.sessionMgr.GetSession(record.SessionID)
	if err != nil || session == nil {
		session, err = h.attemptSessionV2(ctx, record, floatOrZeroHandlerV3(record.NormalizedRequest.StartPosition), false)
		if err != nil {
			return playbackStoreOperationError()
		}
		h.fillDetachedSession(ctx, session, record.CreatedAt)
		applyAttemptPlanFacts(session, record, false)
	}
	session.StartedAt = time.Now()
	session.IsPaused = false
	session.PreparingParty = false
	start := h.lifecycleStart(ctx, session, LifecycleFrontendNative)
	var event watchsync.ScrobbleEvent
	if !session.DisableProgressPersistence && h.WatchScrobbler != nil {
		// A part of a multipart video reports its place on the whole item.
		if placed, ok := h.sessionScrobbleEvent(ctx, session, file); ok {
			event = placed
			event.OccurredAt = start.StartedAt
		}
	}
	var transition LifecycleTransition
	won, err := store.ActivateWatchPartyPreparation(ctx, p.RoomID, record.SessionID, record.PartyPreparationRevision, func(tx pgx.Tx) error {
		var writeErr error
		transition, writeErr = h.writePartyStart(ctx, tx, start, event)
		return writeErr
	})
	if err != nil {
		return playbackStoreOperationError()
	}
	if !won {
		// A second acknowledgement is harmless, but a stale session or a
		// scheduled command that hasn't executed yet cannot authorize progress.
		latest, err := h.PlanStoreV3.GetAttempt(ctx, record.SessionID)
		if err != nil {
			return playbackStoreOperationError()
		}
		if latest.StoppedAt != nil || latest.PartyPreparationRevision != 0 {
			return errPartyNotPlaying
		}
		h.releaseLocalPreparation(record.SessionID)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	h.releaseLocalPreparation(record.SessionID)
	slog.InfoContext(ctx, "watch party preparation started playing",
		logComponentKey, playbackLogValueV3, "playback_attempt_id", record.PlaybackAttemptID,
		"delivery", record.CurrentPlan.Delivery, "preparation_ms", time.Since(record.CreatedAt).Milliseconds())
	if _, ready := h.lifecycleEventsReady(); ready && transition.Started {
		h.publishLifecycle(ctx, transition, start.LiveRow)
	}
	h.enqueuePlaybackStartSideEffectsV3(ctx, session, file, nil, record.UserID, record.ProfileID, nil, true)
	return nil
}

func (h *PlaybackHandler) writePartyStart(ctx context.Context, tx pgx.Tx, start LifecycleStart, event watchsync.ScrobbleEvent) (LifecycleTransition, error) {
	var transition LifecycleTransition
	var started bool
	var err error
	if tx != nil {
		transition, started, err = writeLifecycleStart(ctx, tx, start)
	} else if store, available := h.AdminStore.(playbackLifecycleStore); available {
		// The in-memory plan store holds its own lock until both writes finish.
		transition, started, err = store.StartLifecycle(ctx, start)
	} else {
		started = true
	}
	if err != nil {
		return LifecycleTransition{}, err
	}
	if !started {
		return LifecycleTransition{}, errPartyNotPlaying
	}
	if event.PlaybackSessionID == "" {
		return transition, nil
	}
	if tx == nil {
		return transition, h.WatchScrobbler.ScrobbleStart(ctx, event)
	}
	queue, ok := h.WatchScrobbler.(partyStartScrobbler)
	if !ok {
		return LifecycleTransition{}, errors.New("watch provider cannot persist a prepared playback start")
	}
	return transition, queue.QueuePartyStart(ctx, tx, event)
}

func (h *PlaybackHandler) dispatchPartyStarts(ctx context.Context, sessionID string) {
	if queue, ok := h.WatchScrobbler.(partyStartScrobbler); ok {
		if err := queue.DispatchPartyStarts(ctx, sessionID); err != nil {
			slog.WarnContext(ctx, "failed to dispatch pending watch party starts", logComponentKey, playbackLogValueV3, "error", err)
		}
	}
}

// The session owning the bytes may be on another API server. That copy
// also has to leave the prepared pause without scrobbling a second resume.
func (h *PlaybackHandler) releaseLocalPreparation(sessionID string) {
	if _, ok := h.partyPreparations.Load(sessionID); !ok {
		return
	}
	unlock := h.progressSideEffectLock(sessionID)
	defer unlock()
	defer h.partyPreparations.Delete(sessionID)
	if session, err := h.sessionMgr.GetSession(sessionID); err == nil && session != nil && session.PreparingParty {
		_ = h.sessionMgr.UpdateProgress(sessionID, session.Position, false)
	}
}

// CancelWatchPartyPreparations runs after the room commits its cancellation.
// The lease sweep handles a crash between those two operations.
func (h *PlaybackHandler) CancelWatchPartyPreparations(ctx context.Context, roomID, transitionID string) {
	if roomID == "" || transitionID == "" {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), partyCleanupTimeout)
	defer cancel()
	h.cancelPreparations(cleanup, roomID, transitionID, time.Time{})
}

func (h *PlaybackHandler) cancelPreparations(ctx context.Context, roomID, transitionID string, before time.Time) {
	store, ok := h.PlanStoreV3.(partyPreparationStore)
	if !ok {
		return
	}
	ids, err := store.CancelWatchPartyPreparations(ctx, roomID, transitionID, before)
	if err != nil {
		slog.WarnContext(ctx, "failed to cancel prepared playback", "component", "api", "error", err)
		return
	}
	if len(ids) > 0 {
		slog.InfoContext(ctx, "watch party preparations canceled", logComponentKey, playbackLogValueV3,
			"expired", roomID == "", "preparations", len(ids))
	}
	for _, id := range ids {
		if err := h.discardPartyPreparation(ctx, id); err != nil {
			slog.WarnContext(ctx, "failed to retire prepared playback", "component", "api", "session", id, "error", err)
		}
	}
}

// The stop already won the attempt row. Give its teardown a fresh deadline
// even if the request or sweep that found it has already ended.
func (h *PlaybackHandler) discardPartyPreparation(ctx context.Context, sessionID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), partyCleanupTimeout)
	defer cancel()
	h.StreamDeny.Deny(ctx, sessionID)
	err := h.dropLiveSessionByID(ctx, sessionID)
	if errors.Is(err, playback.ErrSessionNotFound) {
		// No local stream to tear down. Revoke the shared recovery data here.
		h.deleteSessionRecipeV3(ctx, sessionID)
		h.deleteProxyGrantV3(ctx, sessionID)
	} else if err != nil {
		return err
	}
	if h.AdminStore != nil {
		if err := h.AdminStore.DeleteSession(ctx, sessionID); err != nil {
			return err
		}
	}
	h.partyPreparations.Delete(sessionID)
	return nil
}

// StartPartyPreparationSweep checks for abandoned preparations. The durable
// store preserves slow viewers with a current room membership and selection.
// Also release local streams promptly when another server accepted the first
// frame or canceled the transition: from the moment this server holds a
// prepared stream the sweep keeps its pace, whatever the store says.
func (h *PlaybackHandler) StartPartyPreparationSweep(ctx context.Context, queues *workpoll.Poller) {
	store, ok := h.PlanStoreV3.(partyPreparationStore)
	if ctx == nil || !ok {
		return
	}
	pending := queues.Watch(workpoll.Queue{
		Name: "party_preparations",
		HasWork: `EXISTS (SELECT 1 FROM playback_v3_attempts WHERE party_preparation_revision IS NOT NULL AND stopped_at IS NULL)
			OR EXISTS (SELECT 1 FROM watch_provider_scrobble_sessions WHERE last_action IN ('party_start_pending', 'party_start_sending') AND stop_sent_at IS NULL)
			OR EXISTS (SELECT 1 FROM watch_provider_scrobble_sessions WHERE last_action IN ('party_stop_pending', 'party_stop_sending') AND stop_sent_at IS NULL)`,
		Every: partyPreparationSweepInterval,
	})
	go func() {
		var nextSweep time.Time
		wait := partyPreparationSweepInterval
		for {
			select {
			case <-ctx.Done():
				return
			case <-pending.C:
			case <-h.partyPrepared:
			case <-time.After(wait):
			}
			now := time.Now()
			cycle, cancel := context.WithTimeout(ctx, 5*time.Second)
			if !now.Before(nextSweep) {
				h.cancelPreparations(cycle, "", "", now.Add(-45*time.Second))
				nextSweep = now.Add(10 * time.Second)
			}
			h.reconcilePartyPreparations(cycle, store)
			cancel()
			wait = pending.Interval
			h.partyPreparations.Range(func(any, any) bool {
				wait = partyPreparationSweepInterval
				return false
			})
		}
	}()
}

func (h *PlaybackHandler) reconcilePartyPreparations(ctx context.Context, store partyPreparationStore) {
	// A fresh replica may have no local sessions at all.
	defer h.dispatchPartyStarts(ctx, "")
	var ids []string
	h.partyPreparations.Range(func(k, _ any) bool {
		if id, ok := k.(string); ok {
			ids = append(ids, id)
		}
		return true
	})
	if len(ids) == 0 {
		return
	}
	changes, err := store.PartyPreparationChanges(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "failed to check prepared sessions", "component", "api", "error", err)
		return
	}
	for _, change := range changes {
		if change.Stopped {
			if err := h.discardPartyPreparation(ctx, change.SessionID); err != nil {
				slog.WarnContext(ctx, "failed to retire prepared session", "component", "api", "error", err)
			}
		} else {
			h.releaseLocalPreparation(change.SessionID)
		}
	}
}
