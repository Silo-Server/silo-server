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

type playbackCommandRecord struct {
	SessionID string
	Name      playback.CommandName
}

// stopPlaybackSession stops a session. reason is PlaybackEndStopped or
// PlaybackEndTerminated only for a genuine user/admin stop (the recipe card is
// then deleted); empty for system teardown such as an ffmpeg-exit cleanup,
// where the card is kept so the client can reconstruct.
func (h *PlaybackHandler) stopPlaybackSession(ctx context.Context, session *playback.Session, reason PlaybackEndReason) error {
	_, err := h.stopPlaybackSessionWithResult(ctx, session, reason, nil)
	return err
}

// stopPlaybackSessionWithResult is stopPlaybackSession reporting the history
// writer's result, which the v2 stop receipt carries.
func (h *PlaybackHandler) stopPlaybackSessionWithResult(ctx context.Context, session *playback.Session, reason PlaybackEndReason, receipt *playback.StopReceiptV3) (watchstate.PlaybackStopResult, error) {
	if h == nil || session == nil || session.ID == "" {
		return watchstate.PlaybackStopResult{}, playback.ErrSessionNotFound
	}
	unlock := h.tm.LockSessionLifecycle(session.ID)
	defer unlock()
	current, err := h.endPlaybackSessionAuthority(ctx, session, reason.userInitiated())
	if err != nil {
		return watchstate.PlaybackStopResult{}, err
	}
	// The stopped attempt owns the final position. A heartbeat may have
	// updated this replica's live snapshot after the stop reached PostgreSQL.
	if receipt != nil && receipt.StopID == stalledStopID(current.ID) {
		// A replay can win finalization before the reaper records the end.
		h.restoreStalledFacts(ctx, current, nil)
	}
	if receipt != nil && receipt.Accepted != nil {
		current.Position, current.IsPaused = receipt.Accepted.Position, receipt.Accepted.IsPaused
		observeEndSample(current, current.Position, current.IsPaused, time.Now())
	}
	return h.finalizeSessionStopWithResult(ctx, current, true, "stop", reason), nil
}

// endPlaybackSessionAuthority ends the live session and revokes its streams
// before optional provider notifications run. The returned snapshot is used
// for history and ordered provider finalization. The caller holds the
// session lifecycle lock through authority and transport cleanup.
func (h *PlaybackHandler) endPlaybackSessionAuthority(ctx context.Context, session *playback.Session, userInitiated bool) (*playback.Session, error) {
	if h == nil || session == nil || session.ID == "" {
		return nil, playback.ErrSessionNotFound
	}
	// Replacement preparation holds this lifecycle lock until its new live
	// session state and durable plan are committed (or rolled back). Wait for
	// that boundary, then reload the route: callers commonly hold a copy taken
	// before the replacement started, and deleting authority from that stale
	// copy would leave the successor transport playable after a successful stop.
	current, err := h.sessionMgr.GetSession(session.ID)
	if err != nil {
		return nil, err
	}
	session = current
	if userInitiated {
		if err := h.deleteRequiredProgressiveRemuxAuthorityV3(ctx, session); err != nil {
			return nil, fmt.Errorf("persist progressive remux stop: %w", err)
		}
		if requiresProgressiveRemuxAuthorityV3(session) {
			if err := h.tm.CancelRemoteTranscode(ctx, remoteTransportID(session), session.TranscodeNodeURL); err != nil {
				return nil, fmt.Errorf("cancel progressive remux transport: %w", err)
			}
		}
	}

	if err := h.sessionMgr.StopSession(session.ID); err != nil {
		return nil, err
	}
	if userInitiated {
		// A user or admin stop is final: revoke the session's stream tokens on
		// every replica, not just the live entry here.
		h.StreamDeny.Deny(ctx, session.ID)
	}
	return session, nil
}

// dropLiveSessionByID removes this replica's copy of a session whose end
// another caller owns: the live authority and the transport go, but no
// history or provider event is written for it.
func (h *PlaybackHandler) dropLiveSessionByID(ctx context.Context, sessionID string) error {
	return h.dropLiveSession(ctx, sessionID, true)
}

// dropLiveSession is dropLiveSessionByID for a caller that chooses whether
// the end is user-initiated (see endPlaybackSessionAuthority).
func (h *PlaybackHandler) dropLiveSession(ctx context.Context, sessionID string, userInitiated bool) error {
	session, err := h.sessionMgr.GetSession(sessionID)
	if err != nil {
		return err
	}
	unlock := h.tm.LockSessionLifecycle(session.ID)
	defer unlock()
	current, err := h.endPlaybackSessionAuthority(ctx, session, userInitiated)
	if err != nil {
		return err
	}
	h.cancelPlaybackStartSideEffectsV3(ctx, current.ID)
	h.cleanupStoppedSessionTransport(ctx, current)
	h.deleteSessionRecipeV3(ctx, current.ID)
	evictLiveSessionFile(h.sessionMgr, current.ID)
	h.syncSessionsNow(ctx, "stop")
	return nil
}

func (h *PlaybackHandler) stopPlaybackSessionByID(ctx context.Context, sessionID string, reason PlaybackEndReason) error {
	if h == nil || sessionID == "" {
		return playback.ErrSessionNotFound
	}
	session, err := h.sessionMgr.GetSession(sessionID)
	if err != nil {
		return err
	}
	return h.stopPlaybackSession(ctx, session, reason)
}

// recordRealtimeStoppedSession shares native history finalization with the
// client's HTTP stop for a player-confirmed administrator stop or terminate.
// Authority is already removed, so the client may have finalized from the
// attempt row while this provider work was queued.
func (h *PlaybackHandler) recordRealtimeStoppedSession(ctx context.Context, session *playback.Session) {
	outcome := h.realtimeStopHistory(ctx, session)
	if outcome.adminLog {
		h.recordAdminStopHistory(ctx, session, outcome.reason)
	}
	if outcome.notify {
		h.notifyStoppedSession(ctx, session, outcome.result, outcome.reason)
	}
}

// realtimeStopOutcome is what a confirmed stop's history leaves to its caller.
type realtimeStopOutcome struct {
	result watchstate.PlaybackStopResult
	// reason is the play's end: that of the stop that won the attempt row,
	// which can be a client stop or an abort the worker finished.
	reason PlaybackEndReason
	// adminLog and notify: the caller still writes the admin log, or tells
	// providers. A finalizer writes the admin log itself, and tells
	// providers unless the worker deferred that notice to its caller.
	adminLog, notify bool
}

// unarbitratedRealtimeStop is the outcome of a stop no attempt row
// arbitrates: the worker records the administrator's end itself.
func unarbitratedRealtimeStop(result watchstate.PlaybackStopResult) realtimeStopOutcome {
	return realtimeStopOutcome{result: result, reason: PlaybackEndTerminated, adminLog: true, notify: true}
}

// realtimeStopHistory records the confirmed stop's watch history and reports
// what its caller still owes: nothing when another stop's finalizer already
// recorded the end and told providers.
func (h *PlaybackHandler) realtimeStopHistory(parent context.Context, session *playback.Session) realtimeStopOutcome {
	store, ok := h.PlanStoreV3.(playback.ProgressStoreV3)
	if !ok {
		return unarbitratedRealtimeStop(h.persistStopAndHistory(parent, session))
	}
	ctx, cancel := context.WithTimeout(parent, stopFinalizationLease)
	defer cancel()
	// This queued worker is the stop's only finalizer, so transient store
	// errors are retried rather than abandoning the stop.
	record, err := h.realtimeProgressAttempt(ctx, session.ID)
	if err != nil {
		slog.WarnContext(ctx, "failed to read realtime stop attempt", "session", session.ID, "error", err)
		return unarbitratedRealtimeStop(watchstate.PlaybackStopResult{})
	}
	if record == nil {
		return unarbitratedRealtimeStop(h.persistStopAndHistory(ctx, session)) // Unsequenced bridge play.
	}
	var final *playback.ProgressSampleV3
	if record.LastSample == nil && session.Position > 0 {
		// A bridge progress report may have updated the live session without
		// a sequenced native sample. Preserve its final resume position.
		final = &playback.ProgressSampleV3{Sequence: record.LastSequence + 1, Position: session.Position, IsPaused: session.IsPaused}
	}
	var receipt playback.StopReceiptV3
	for range 3 {
		// The CAS is idempotent for one stop id, so a retry after an
		// ambiguous failure replays the stored receipt.
		receipt, _, err = store.StopAttempt(ctx, session.ID, adminStopID(session.ID), final)
		if err == nil || errors.Is(err, playback.ErrSessionNotFound) || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		slog.WarnContext(ctx, "failed to record realtime stop attempt", "session", session.ID, "error", err)
		return unarbitratedRealtimeStop(watchstate.PlaybackStopResult{})
	}
	// An administrator end that finalized the receipt without a history row
	// (nothing to record, or a failed write) is written from this snapshot.
	// Whoever finalized a receipt wrote the admin log and told providers, so
	// only this worker's own finalization leaves the notice to it.
	if receipt.Unplayed {
		if !receipt.Finalized {
			h.finalizeRealtimeStop(parent, store, record, session.ID, receipt, stopFinalizationLease)
		}
		return realtimeStopOutcome{}
	}
	markerWithoutHistory := receipt.Finalized && receipt.HistoryID == "" && receipt.StopID == adminStopID(session.ID)
	var committed *watchstate.PlaybackStopResult
	if !receipt.Finalized {
		// recordRealtimeStoppedSession tells providers once the history is
		// written, from the confirmed snapshot; the finalizer must not too.
		// A competing finalizer that finishes first told them itself.
		finalizeCtx, notice := withProviderNoticeDeferred(parent)
		// The confirmed stop removed the live copy, so the finalizer records
		// from the attempt row; the copy's measurement goes with it.
		finalizeCtx = withEndWatch(finalizeCtx, session)
		receipt = h.finalizeRealtimeStop(finalizeCtx, store, record, session.ID, receipt, stopFinalizationLease)
		committed = notice.result
	}
	// Finalization may have spent the first context's whole budget.
	ctx, cancelResult := context.WithTimeout(parent, stopFinalizationLease)
	defer cancelResult()
	if receipt.Accepted != nil {
		session.Position = receipt.Accepted.Position
		session.IsPaused = receipt.Accepted.IsPaused
	}
	reason := receiptEndReason(session.ID, receipt)
	if committed != nil {
		// Use the exact position and completion that reached history, even
		// if the catalog changes or is unavailable after the write.
		return realtimeStopOutcome{result: *committed, reason: reason, notify: true}
	}
	if markerWithoutHistory {
		receipt.HistoryID = h.persistStopAndHistory(h.withNativeStop(ctx, record, session.ID, receipt), session).HistoryID
		if receipt.HistoryID != "" {
			if err := store.RecordStopReceipt(ctx, session.ID, receipt); err != nil {
				slog.WarnContext(ctx, "failed to record realtime stop history receipt", "session", session.ID, "error", err)
			}
		}
	}
	result := watchstate.PlaybackStopResult{HistoryID: receipt.HistoryID, FinalPositionSeconds: session.Position}
	file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(session), session.MediaFileID)
	if err == nil && file != nil {
		result.MediaItemID = playbackProgressTarget(file)
		result.DurationSeconds = float64(file.Duration)
		var frame progressFrame
		ok := false
		if result.HistoryID != "" && !session.DisableProgressPersistence {
			var frameErr error
			frame, frameErr = h.sessionProgressFrame(ctx, session, file, session.Position)
			ok = frameErr == nil
		}
		switch {
		case ok:
			// A part of a multipart presentation reports its position on
			// the item's whole timeline, as its progress was saved.
			result.FinalPositionSeconds, result.DurationSeconds = frame.position, frame.duration
		case file.PresentationPartTotal > 1:
			// Without its place on the timeline a part's position is local
			// to it; leaving the item out makes the watch-provider event
			// place it again, or skip it, instead of sending that.
			result.MediaItemID = ""
		}
		result.Completed = ok && frame.thresholds.Watched(frame.position, frame.duration)
	}
	return realtimeStopOutcome{result: result, reason: reason}
}

// finalizeRealtimeStop runs stop finalization for the one queued realtime
// worker, which no client request will retry. A finalizer on another replica
// may claim the stop just before this worker and die; its lease then outlasts
// a single round. Each round's budget ends before the lease it claims, so a
// second round outlasts that competitor without finalizing on an expired claim.
func (h *PlaybackHandler) finalizeRealtimeStop(parent context.Context, store playback.ProgressStoreV3, record *playback.AttemptRecordV3, sessionID string, receipt playback.StopReceiptV3, round time.Duration) playback.StopReceiptV3 {
	for range 2 {
		ctx, cancel := context.WithTimeout(parent, round)
		receipt = h.finalizeStopV2(ctx, store, record, sessionID, receipt)
		cancel()
		if receipt.Finalized {
			break
		}
	}
	return receipt
}

func (h *PlaybackHandler) abortPlaybackSession(ctx context.Context, session *playback.Session) error {
	if h == nil || session == nil || session.ID == "" {
		return playback.ErrSessionNotFound
	}

	if err := h.sessionMgr.StopSession(session.ID); err != nil {
		return err
	}
	claim := claimNativeEnd(ctx, h.PlanStoreV3, h.StreamDeny, session.ID, abortStopID(session.ID))
	defer h.forgetProgressSideEffectLock(session.ID)
	if !claim.ownEnd(abortStopID(session.ID)) {
		// An earlier stop won the row and never finished: finish it as
		// that stop, then tear down as an abort without its writers.
		h.FinishOtherEnd(withEndWatch(ctx, session), claim, session.ID)
		h.finalizeSessionAbort(ctx, session, true, "abort", nativeEndClaim{})
		return nil
	}
	claim.applyAccepted(session)
	h.finalizeSessionAbort(ctx, session, true, "abort", claim)
	claim.finish(ctx, session.ID, "")
	return nil
}

func (h *PlaybackHandler) abortPlaybackSessionByID(ctx context.Context, sessionID string) error {
	if h == nil || sessionID == "" {
		return playback.ErrSessionNotFound
	}
	session, err := h.sessionMgr.GetSession(sessionID)
	if err != nil {
		return err
	}
	return h.abortPlaybackSession(ctx, session)
}

// adminStopMarker records an administrator's stop while the player carries
// it out. The player confirms over its control socket and may send its own
// HTTP stop as it leaves; that stop can win the attempt before the server
// stops it under the administrator's stop id. The stop that wins copies the
// mark into its receipt, so either end records the administrator's
// (receiptEndReason). Neither write counts as progress.
type adminStopMarker interface {
	// MarkAdminStop records that commandID was issued to the player.
	MarkAdminStop(ctx context.Context, sessionID, commandID string) error
	// ClearAdminStop withdraws commandID's mark, and no other command's.
	ClearAdminStop(ctx context.Context, sessionID, commandID string) error
}

// markAdminStop sets the attempt's administrator stop mark for commandID, or
// withdraws commandID's mark when requested is false; overlapping stops keep
// one mark each. The write is bounded like the other store calls on the
// command and socket paths; a failure only leaves the player's own stop
// recorded as its own, as before the mark existed.
func (h *PlaybackHandler) markAdminStop(sessionID, commandID string, requested bool) {
	marker, ok := h.PlanStoreV3.(adminStopMarker)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), realtimeReceiptReadBudget)
	defer cancel()
	var err error
	if requested {
		err = marker.MarkAdminStop(ctx, sessionID, commandID)
	} else {
		err = marker.ClearAdminStop(ctx, sessionID, commandID)
	}
	if err != nil {
		slog.WarnContext(ctx, "failed to record an administrator's pending stop", "session", sessionID, "playback_session_id", sessionID, "command", commandID, "requested", requested, "error", err)
	}
}

func (h *PlaybackHandler) rememberRealtimeCommand(commandID, sessionID string, name playback.CommandName) {
	if h == nil || commandID == "" || sessionID == "" {
		return
	}

	h.realtimeCommandMu.Lock()
	h.realtimeCommands[commandID] = playbackCommandRecord{
		SessionID: sessionID,
		Name:      name,
	}
	h.realtimeCommandMu.Unlock()
}

func (h *PlaybackHandler) forgetRealtimeCommand(commandID string) {
	if h == nil || commandID == "" {
		return
	}

	h.realtimeCommandMu.Lock()
	delete(h.realtimeCommands, commandID)
	h.realtimeCommandMu.Unlock()
}

// realtimeResultKey names one command on one session. Command ids are chosen
// by administrators and are only unique within a session's ledger, so a
// waiter never matches another session's result.
type realtimeResultKey struct {
	sessionID string
	commandID string
}

// awaitRealtimeResult registers interest in the player's result for one
// command. The returned channel receives that result's status; release
// removes the registration. Register before the command is written, so a
// result that arrives before the caller starts waiting is not missed.
func (h *PlaybackHandler) awaitRealtimeResult(sessionID, commandID string) (<-chan playback.RealtimeResultStatus, func()) {
	key := realtimeResultKey{sessionID: sessionID, commandID: commandID}
	answered := make(chan playback.RealtimeResultStatus, 1)
	h.realtimeCommandMu.Lock()
	if h.realtimeResultWaiters == nil {
		h.realtimeResultWaiters = map[realtimeResultKey]chan playback.RealtimeResultStatus{}
	}
	h.realtimeResultWaiters[key] = answered
	h.realtimeCommandMu.Unlock()
	return answered, func() {
		h.realtimeCommandMu.Lock()
		if h.realtimeResultWaiters[key] == answered {
			delete(h.realtimeResultWaiters, key)
		}
		h.realtimeCommandMu.Unlock()
	}
}

// signalRealtimeResult hands the result's status to the waiter for this
// session's command, if any. The first result wins.
func (h *PlaybackHandler) signalRealtimeResult(sessionID, commandID string, status playback.RealtimeResultStatus) {
	key := realtimeResultKey{sessionID: sessionID, commandID: commandID}
	h.realtimeCommandMu.Lock()
	if answered, ok := h.realtimeResultWaiters[key]; ok {
		answered <- status // buffered for one, and removed before a second
		delete(h.realtimeResultWaiters, key)
	}
	h.realtimeCommandMu.Unlock()
}

func (h *PlaybackHandler) getRealtimeCommand(commandID string) (playbackCommandRecord, bool) {
	if h == nil || commandID == "" {
		return playbackCommandRecord{}, false
	}

	h.realtimeCommandMu.Lock()
	record, ok := h.realtimeCommands[commandID]
	h.realtimeCommandMu.Unlock()
	return record, ok
}

func (h *PlaybackHandler) setRealtimeConnectionState(sessionID string, connected bool) bool {
	if h == nil || sessionID == "" {
		return false
	}

	type realtimeStateSetter interface {
		SetRealtimeConnection(sessionID string, connected bool) error
	}

	mgr, ok := h.sessionMgr.(realtimeStateSetter)
	if !ok {
		return false
	}

	session, err := playback.ControllableSession(h.sessionMgr, sessionID)
	if err == nil && session != nil && session.HasRealtimeConnection == connected {
		return false
	}

	if err := mgr.SetRealtimeConnection(sessionID, connected); err != nil {
		if errors.Is(err, playback.ErrSessionNotFound) {
			return false
		}
		slog.Warn("failed to update realtime connection state", "session", sessionID, "connected", connected, "error", err)
		return false
	}
	if h.StreamTelemetry != nil {
		h.StreamTelemetry.SetRealtimeConnection(sessionID, connected)
	}
	return true
}

const maxPendingRealtimeResults = 32

// realtimeReceiptReadBudget bounds the progress-sequence read a pause or
// resume result makes on the socket reader; see defaultPlaybackControlDeadline.
const realtimeReceiptReadBudget = time.Second

type realtimeResultQueue struct {
	pending        []func()
	done           chan struct{}
	terminalQueued bool
}

// runRealtimeResult orders results through one worker per session. When a
// slow provider fills the queue, its last pending pause state is superseded
// by the newest one. Terminal finalization is always retained: the caller
// has already removed session authority, so later terminal results cannot
// enqueue another finalization for the same session.
func (h *PlaybackHandler) runRealtimeResult(sessionID string, background bool, apply func()) {
	h.realtimeResultMu.Lock()
	if h.realtimeResultQueues == nil {
		h.realtimeResultQueues = make(map[string]*realtimeResultQueue)
	}
	if queue := h.realtimeResultQueues[sessionID]; queue != nil {
		if queue.terminalQueued {
			h.realtimeResultMu.Unlock()
			return
		}
		if !background {
			queue.terminalQueued = true
		}
		if background && len(queue.pending) >= maxPendingRealtimeResults {
			queue.pending[len(queue.pending)-1] = apply
		} else {
			queue.pending = append(queue.pending, apply)
		}
		h.realtimeResultMu.Unlock()
		return
	}
	queue := &realtimeResultQueue{done: make(chan struct{}), terminalQueued: !background}
	h.realtimeResultQueues[sessionID] = queue
	h.realtimeResultMu.Unlock()
	run := func() {
		apply()
		for {
			h.realtimeResultMu.Lock()
			if len(queue.pending) == 0 {
				delete(h.realtimeResultQueues, sessionID)
				close(queue.done)
				h.realtimeResultMu.Unlock()
				return
			}
			next := queue.pending[0]
			queue.pending[0] = nil
			queue.pending = queue.pending[1:]
			h.realtimeResultMu.Unlock()
			next()
		}
	}
	if background {
		go run()
		return
	}
	run()
}

// setConfirmedPauseState applies a pause or resume the player confirmed over
// its control lane. When the state changed it syncs the admin session views. The
// watch provider learns of it from the player's own report (scrobblePauseChange).
func (h *PlaybackHandler) setConfirmedPauseState(sessionID string, paused bool, receivedSequence int64) {
	type pauseSetter interface {
		SetPaused(sessionID string, paused bool, acceptedSequence int64, latest *playback.ProgressSampleV3) (bool, error)
	}
	mgr, ok := h.sessionMgr.(pauseSetter)
	if !ok {
		return
	}
	// Progress side effects hold this lock while they compare the old and new
	// pause state, so a report racing this change syncs it at most once.
	unlock := h.progressSideEffectLock(sessionID)
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	attempt, err := h.realtimeProgressAttempt(ctx, sessionID)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "failed to read progress sequence for confirmed pause", "session", sessionID, "error", err)
		return
	}
	if attempt != nil && (attempt.PartyPreparationRevision != 0 || attempt.StoppedAt != nil) {
		return // A play that ended, possibly on another server, stays ended.
	}
	var acceptedSequence int64
	if attempt != nil {
		acceptedSequence = attempt.LastSequence
	}
	// Another replica may have accepted progress without holding this live
	// session, so offer the latest accepted sample even at the receipt
	// sequence; otherwise the snapshot below uses a stale position. Progress accepted after receipt is a newer player
	// observation, so its pause state also supersedes the command's.
	var latest *playback.ProgressSampleV3
	if attempt != nil {
		latest = attempt.LastSample
	}
	if acceptedSequence > receivedSequence {
		if attempt.LastSample == nil {
			return
		}
		paused = attempt.LastSample.IsPaused
	}
	changed, err := mgr.SetPaused(sessionID, paused, acceptedSequence, latest)
	if err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			slog.Warn("failed to apply confirmed pause state", "session", sessionID, "playback_session_id", sessionID, "error", err)
		}
		return
	}
	// The admin list reads the pause state from the lifecycle row, so it
	// moves before the sync that cues monitors to re-read the list. It moves
	// even when this copy already had the state: progress another replica
	// accepted can have moved the row without reaching this copy. A moved
	// row is synced too: SetPaused adopted that sample's position above, and
	// the sync announces sessions.replaced when the snapshot it writes changed.
	rowChanged := h.sessionPauseConfirmed(context.Background(), sessionID, paused, receivedSequence)
	if !changed && !rowChanged {
		return
	}
	syncCtx, cancelSync := context.WithTimeout(context.Background(), 10*time.Second)
	h.syncSessionsNow(syncCtx, "realtime_pause")
	cancelSync()
}

func (h *PlaybackHandler) realtimeProgressAttempt(ctx context.Context, sessionID string) (*playback.AttemptRecordV3, error) {
	if h.PlanStoreV3 == nil {
		return nil, nil
	}
	var err error
	for range 3 {
		var attempt *playback.AttemptRecordV3
		attempt, err = h.PlanStoreV3.GetAttempt(ctx, sessionID)
		if errors.Is(err, playback.ErrSessionNotFound) {
			return nil, nil // Bridge sessions may have no native attempt row.
		}
		if err == nil {
			return attempt, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, err
}
