package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// Playback session lifecycle: each session's announced state (playing,
// paused, stopped) lives in playback_session_lifecycle, and every transition
// takes the next number of one global sequence in the statement that makes
// it. The admin sessions channel carries each transition as a session.*
// event; delivery is at most once, and the list and history routes carry the
// same numbers so a monitor can order what it reads against what it heard.
// docs/architecture/playback-lifecycle.md describes the rules.

// Lifecycle states.
const (
	LifecyclePlaying = "playing"
	LifecyclePaused  = "paused"
	LifecycleStopped = "stopped"
)

// Lifecycle frontends: the surface a session started from. Only native
// sessions order their pause transitions by the client's progress sequence;
// the others take database arrival order.
const (
	LifecycleFrontendNative   = "native"
	LifecycleFrontendJellyfin = "jellyfin"
	LifecycleFrontendABS      = "abs"
)

// Lifecycle event names on the sessions channel.
const (
	LifecycleEventStarted = "session.started"
	LifecycleEventPaused  = "session.paused"
	LifecycleEventResumed = "session.resumed"
	LifecycleEventStopped = "session.stopped"
)

// LifecycleTransition is one change of a session's announced state.
type LifecycleTransition struct {
	SessionID string
	Seq       int64
	At        time.Time
	State     string
	EndReason PlaybackEndReason
	// Started marks the transition that began the session, as opposed to a
	// resume, which also moves it to playing.
	Started bool
}

func (t LifecycleTransition) eventName() string {
	switch {
	case t.Started:
		return LifecycleEventStarted
	case t.State == LifecyclePaused:
		return LifecycleEventPaused
	case t.State == LifecycleStopped:
		return LifecycleEventStopped
	default:
		return LifecycleEventResumed
	}
}

// LifecycleStart is what a session's lifecycle row records when it starts.
type LifecycleStart struct {
	SessionID            string
	Frontend             string
	UserID               int
	ProfileID            string
	MediaFileID          int
	RequestedMediaFileID int
	PersistenceDisabled  bool
	StartedAt            time.Time
	// LiveRow is the session's playback_sessions_sync row as a sync would
	// write it now (worker.SessionSyncRowJSON).
	LiveRow json.RawMessage
	// Watch is the session's watch-time measurement so far; nil when it has
	// none yet.
	Watch json.RawMessage
}

// playbackLifecycleStore is the admin store's side of session lifecycle.
type playbackLifecycleStore interface {
	// StartLifecycle records a session's start. ok is false when the
	// session already has a row: it was announced, or it already ended.
	StartLifecycle(ctx context.Context, start LifecycleStart) (LifecycleTransition, bool, error)
	// SetLifecyclePaused moves a session that does not order its pauses by
	// a client sequence to paused or playing. ok is false when nothing
	// changed.
	SetLifecyclePaused(ctx context.Context, sessionID string, paused bool) (LifecycleTransition, bool, error)
	// ConfirmLifecyclePause moves a native session to the pause state its
	// player confirmed over the control socket, unless the attempt accepted
	// progress after the confirmation was received at receivedSequence. ok
	// is false when nothing changed.
	ConfirmLifecyclePause(ctx context.Context, sessionID string, paused bool, receivedSequence int64) (LifecycleTransition, bool, error)
	// RecordEnd ends the session's lifecycle and records its admin history
	// row in one transaction. The row takes the reason of the end that
	// stopped the lifecycle first, which may be an earlier one than entry's.
	// ok is true only for the end that moved an announced session to
	// stopped.
	RecordEnd(ctx context.Context, entry AdminPlaybackHistoryEntry, frontend string) (LifecycleTransition, bool, error)
}

func (s *PGPlaybackAdminStore) StartLifecycle(ctx context.Context, start LifecycleStart) (LifecycleTransition, bool, error) {
	if s == nil || s.pool == nil {
		return LifecycleTransition{}, false, nil
	}
	return writeLifecycleStart(ctx, s.pool, start)
}

func writeLifecycleStart(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, start LifecycleStart) (LifecycleTransition, bool, error) {
	facts := start.LiveRow
	if len(facts) == 0 {
		facts = json.RawMessage("{}")
	}
	t := LifecycleTransition{SessionID: start.SessionID, State: LifecyclePlaying, Started: true}
	// The state starts at the attempt's latest accepted sample, read under a
	// share lock: progress accepted before the row exists is not lost, and
	// progress after it waits for the row and then updates it. The start is
	// where its progress time begins (playback.SharedProgressSQL).
	err := db.QueryRow(ctx, `
		WITH accepted AS (
			SELECT COALESCE((last_sample->>'is_paused')::boolean, FALSE) AS paused
			FROM playback_v3_attempts WHERE session_id = $1 FOR SHARE
		)
		INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id,
			 progress_persistence_disabled, started_at, start_facts, watch, activity_at, updated_at)
		VALUES ($1, $2, CASE WHEN (SELECT paused FROM accepted) THEN 'paused' ELSE 'playing' END,
			nextval('playback_session_lifecycle_seq'), $3, $4, $5, $6, $7, $8, $9::jsonb, $10::jsonb, NOW(), NOW())
		ON CONFLICT (session_id) DO NOTHING
		RETURNING seq, updated_at, state`,
		start.SessionID, start.Frontend, start.UserID, start.ProfileID, start.MediaFileID,
		start.RequestedMediaFileID, start.PersistenceDisabled, start.StartedAt, string(facts), nullableJSON(start.Watch)).Scan(&t.Seq, &t.At, &t.State)
	if errors.Is(err, pgx.ErrNoRows) {
		return LifecycleTransition{}, false, nil
	}
	if err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording playback lifecycle start: %w", err)
	}
	return t, true, nil
}

func (s *PGPlaybackAdminStore) SetLifecyclePaused(ctx context.Context, sessionID string, paused bool) (LifecycleTransition, bool, error) {
	if s == nil || s.pool == nil {
		return LifecycleTransition{}, false, nil
	}
	t := LifecycleTransition{SessionID: sessionID, State: lifecycleState(paused)}
	err := s.pool.QueryRow(ctx, `
		UPDATE playback_session_lifecycle
		SET state = $2, seq = nextval('playback_session_lifecycle_seq'), updated_at = NOW()
		WHERE session_id = $1 AND frontend <> 'native' AND state NOT IN ('stopped', $2)
		RETURNING seq, updated_at`, sessionID, t.State).Scan(&t.Seq, &t.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return LifecycleTransition{}, false, nil
	}
	if err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording playback lifecycle pause: %w", err)
	}
	return t, true, nil
}

func (s *PGPlaybackAdminStore) ConfirmLifecyclePause(ctx context.Context, sessionID string, paused bool, receivedSequence int64) (LifecycleTransition, bool, error) {
	if s == nil || s.pool == nil {
		return LifecycleTransition{}, false, nil
	}
	t := LifecycleTransition{SessionID: sessionID, State: lifecycleState(paused)}
	// The share lock on the attempt row orders the confirmation against
	// ApplyProgress, which holds that row's lock while it writes the
	// lifecycle: progress committed first and newer than the receipt fails
	// the sequence check, and progress committed later sets its own state.
	err := s.pool.QueryRow(ctx, `
		WITH attempt AS (
			SELECT 1 FROM playback_v3_attempts
			WHERE session_id = $1::uuid AND expires_at > NOW() AND stopped_at IS NULL AND last_sequence <= $3
			FOR SHARE
		)
		UPDATE playback_session_lifecycle
		SET state = $2, seq = nextval('playback_session_lifecycle_seq'), updated_at = NOW()
		WHERE session_id = $1 AND frontend = 'native' AND state NOT IN ('stopped', $2)
		  AND EXISTS (SELECT 1 FROM attempt)
		RETURNING seq, updated_at`, sessionID, t.State, receivedSequence).Scan(&t.Seq, &t.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return LifecycleTransition{}, false, nil
	}
	if err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording confirmed playback pause: %w", err)
	}
	return t, true, nil
}

func (s *PGPlaybackAdminStore) RecordEnd(ctx context.Context, entry AdminPlaybackHistoryEntry, frontend string) (LifecycleTransition, bool, error) {
	if s == nil || s.pool == nil {
		return LifecycleTransition{}, false, nil
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording playback end: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t := LifecycleTransition{SessionID: entry.SessionID, State: LifecycleStopped, EndReason: entry.EndReason}
	var inserted bool
	// A session with no row was never announced (it started before rows
	// existed, or its stop overtook its start): the end leaves a stopped
	// row, so a late start announces nothing, and publishes nothing itself.
	err = tx.QueryRow(ctx, `
		INSERT INTO playback_session_lifecycle
			(session_id, frontend, state, end_reason, seq, user_id, profile_id, media_file_id,
			 requested_media_file_id, started_at, updated_at)
		VALUES ($1, $2, 'stopped', $3, nextval('playback_session_lifecycle_seq'), $4, $5, $6, $6, $7::timestamptz, NOW())
		ON CONFLICT (session_id) DO UPDATE SET
			-- The number is taken under the row lock, not with the VALUES:
			-- a pause that commits while this waits must stay lower.
			state = 'stopped', end_reason = EXCLUDED.end_reason,
			seq = nextval('playback_session_lifecycle_seq'), updated_at = NOW()
		WHERE playback_session_lifecycle.state <> 'stopped'
		RETURNING seq, updated_at, xmax = 0`,
		entry.SessionID, frontend, string(entry.EndReason), entry.UserID, entry.ProfileID, entry.MediaFileID,
		entry.StartedAt).Scan(&t.Seq, &t.At, &inserted)
	won := err == nil && !inserted
	if errors.Is(err, pgx.ErrNoRows) {
		// Another end stopped the lifecycle first; the history row records
		// its reason.
		var reason string
		if err = tx.QueryRow(ctx, `SELECT seq, updated_at, end_reason FROM playback_session_lifecycle WHERE session_id = $1`,
			entry.SessionID).Scan(&t.Seq, &t.At, &reason); err == nil {
			t.EndReason = PlaybackEndReason(reason)
		}
	}
	if err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording playback lifecycle end: %w", err)
	}
	entry.EndReason = t.EndReason
	if err := tx.SendBatch(ctx, historyBatch(entry)).Close(); err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording playback history: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE admin_playback_history SET lifecycle_seq = $2
		WHERE session_id = $1 AND lifecycle_seq IS DISTINCT FROM $2`, entry.SessionID, t.Seq); err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording playback history sequence: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return LifecycleTransition{}, false, fmt.Errorf("recording playback end: %w", err)
	}
	return t, won, nil
}

func lifecycleState(paused bool) string {
	if paused {
		return LifecyclePaused
	}
	return LifecyclePlaying
}

// PlaybackLifecycleEventView is a lifecycle transition with the views its
// event carries, before the native API renders it.
type PlaybackLifecycleEventView struct {
	Transition LifecycleTransition
	// Session is the session's live admin row; nil when no server has one.
	Session *AdminPlaybackSessionView
	// History is the admin history row an end recorded, as stored.
	History *AdminPlaybackHistoryRow
}

// PlaybackLifecycleEncoder renders a lifecycle event in the native API's
// shapes (apiv2 owns them).
type PlaybackLifecycleEncoder interface {
	EncodePlaybackLifecycleEvent(PlaybackLifecycleEventView) any
}

// PlaybackLifecycleViews reads the views a lifecycle event carries.
type PlaybackLifecycleViews interface {
	ReadAdminPlaybackSessions(ctx context.Context, query PlaybackSessionsQuery, after string, limit int) ([]AdminPlaybackSessionView, error)
	ReadAdminPlaybackHistoryEntry(ctx context.Context, sessionID string) (*AdminPlaybackHistoryRow, error)
}

// lifecycleEventsReady reports whether this server announces lifecycle
// transitions: a store for them, a hub to publish on and the native views.
func (h *PlaybackHandler) lifecycleEventsReady() (playbackLifecycleStore, bool) {
	if h == nil || h.EventsHub == nil || h.LifecycleEncoder == nil || h.LifecycleViews == nil {
		return nil, false
	}
	store, ok := h.AdminStore.(playbackLifecycleStore)
	return store, ok
}

const lifecyclePublishQueueSize = 256

// enqueueLifecyclePublish dispatches lifecycle event publication onto a single
// per-handler FIFO worker so POST /start does not block on admin-view DB joins
// and Redis publishes, while started/paused/resumed/stopped transitions still
// publish in strict sequence order.
func (h *PlaybackHandler) enqueueLifecyclePublish(fn func()) {
	h.lifecyclePublishMu.Lock()
	if h.lifecyclePublishClosed {
		h.lifecyclePublishMu.Unlock()
		fn()
		return
	}
	if h.lifecyclePublishCh == nil {
		ch := make(chan func(), lifecyclePublishQueueSize)
		done := make(chan struct{})
		h.lifecyclePublishCh = ch
		h.lifecyclePublishDone = done
		go func() {
			defer close(done)
			for job := range ch {
				job()
			}
		}()
	}
	ch := h.lifecyclePublishCh
	h.lifecyclePublishMu.Unlock()
	select {
	case ch <- fn:
	default:
		// Queue saturated: run synchronously rather than drop an admin event.
		fn()
	}
}

// DrainLifecyclePublishes flushes and stops the async lifecycle publish worker.
func (h *PlaybackHandler) DrainLifecyclePublishes() {
	if h == nil {
		return
	}
	h.lifecyclePublishMu.Lock()
	if h.lifecyclePublishClosed {
		done := h.lifecyclePublishDone
		h.lifecyclePublishMu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	h.lifecyclePublishClosed = true
	ch := h.lifecyclePublishCh
	done := h.lifecyclePublishDone
	h.lifecyclePublishMu.Unlock()
	if ch != nil {
		close(ch)
		<-done
	}
}

// SessionStarted records a session's start and announces it. A session
// whose id already has a lifecycle row (a reconstruction, or one whose stop
// arrived first) announces nothing.
func (h *PlaybackHandler) SessionStarted(ctx context.Context, session *playback.Session, frontend string) {
	store, ok := h.lifecycleEventsReady()
	if !ok || session == nil || lifecycleIDParam(session.ID) == nil {
		return
	}
	writeCtx, cancel := lifecycleContext(ctx)
	defer cancel()
	start := h.lifecycleStart(writeCtx, session, frontend)
	t, started, err := store.StartLifecycle(writeCtx, start)
	if err != nil {
		slog.WarnContext(writeCtx, "failed to record a session start", "component", "api", "session", session.ID, "error", err)
		return
	}
	if started {
		detached := start.LiveRow
		baseCtx := context.WithoutCancel(ctx)
		h.enqueueLifecyclePublish(func() {
			pubCtx, pubCancel := lifecycleContext(baseCtx)
			defer pubCancel()
			h.publishLifecycle(pubCtx, t, detached)
		})
	}
}

func (h *PlaybackHandler) lifecycleStart(ctx context.Context, session *playback.Session, frontend string) LifecycleStart {
	var row json.RawMessage
	if h.LiveRowJSON != nil {
		var err error
		if row, err = h.LiveRowJSON(session); err != nil {
			slog.WarnContext(ctx, "failed to render a starting session's live row", "component", "api", "session", session.ID, "error", err)
		}
	}
	return LifecycleStart{
		SessionID: session.ID, Frontend: frontend, UserID: session.UserID, ProfileID: session.ProfileID,
		MediaFileID: session.MediaFileID, RequestedMediaFileID: requestedMediaFileID(session),
		PersistenceDisabled: session.DisableProgressPersistence, StartedAt: session.StartedAt, LiveRow: row,
		Watch: playback.WatchTimeJSON(session.Watch),
	}
}

// SessionPauseReported records a pause or resume a client reported without
// a progress sequence (Jellyfin, Audiobookshelf, the v1 bridge) and
// announces it when it changed the session's state.
func (h *PlaybackHandler) SessionPauseReported(ctx context.Context, sessionID string, paused bool) {
	store, ok := h.lifecycleEventsReady()
	if !ok || lifecycleIDParam(sessionID) == nil {
		return
	}
	ctx, cancel := lifecycleContext(ctx)
	defer cancel()
	t, changed, err := store.SetLifecyclePaused(ctx, sessionID, paused)
	if err != nil {
		slog.WarnContext(ctx, "failed to record a session pause", "component", "api", "session", sessionID, "error", err)
		return
	}
	if changed {
		baseCtx := context.WithoutCancel(ctx)
		h.enqueueLifecyclePublish(func() {
			pubCtx, pubCancel := lifecycleContext(baseCtx)
			defer pubCancel()
			h.publishLifecycle(pubCtx, t, nil)
		})
	}
}

// sessionPauseConfirmed records a pause or resume a native player confirmed
// over its control socket, received when the attempt's last accepted
// progress sequence was receivedSequence, and announces it when it changed
// the session's state. The admin list reads the pause state from this row,
// so it must commit before the sync that cues monitors to re-read the list.
// It reports whether the row changed.
func (h *PlaybackHandler) sessionPauseConfirmed(ctx context.Context, sessionID string, paused bool, receivedSequence int64) bool {
	store, ok := h.AdminStore.(playbackLifecycleStore)
	if !ok || lifecycleIDParam(sessionID) == nil {
		return false
	}
	writeCtx, cancel := lifecycleContext(ctx)
	defer cancel()
	t, changed, err := store.ConfirmLifecyclePause(writeCtx, sessionID, paused, receivedSequence)
	if err != nil {
		slog.WarnContext(writeCtx, "failed to record a confirmed session pause", "component", "api", "session", sessionID, "error", err)
		return false
	}
	if _, ready := h.lifecycleEventsReady(); changed && ready {
		baseCtx := context.WithoutCancel(ctx)
		h.enqueueLifecyclePublish(func() {
			pubCtx, pubCancel := lifecycleContext(baseCtx)
			defer pubCancel()
			h.publishLifecycle(pubCtx, t, nil)
		})
	}
	return changed
}

// publishSequencedPause announces a pause or resume a native client's
// accepted progress made (ApplyProgress commits it with the sample).
func (h *PlaybackHandler) publishSequencedPause(ctx context.Context, sessionID string, change *playback.LifecycleChangeV3) {
	if change == nil {
		return
	}
	if _, ok := h.lifecycleEventsReady(); !ok {
		return
	}
	t := LifecycleTransition{SessionID: sessionID, Seq: change.Seq, At: change.At, State: lifecycleState(change.Paused)}
	baseCtx := context.WithoutCancel(ctx)
	h.enqueueLifecyclePublish(func() {
		pubCtx, pubCancel := lifecycleContext(baseCtx)
		defer pubCancel()
		h.publishLifecycle(pubCtx, t, nil)
	})
}

// noteProgressReceipt counts an applied report as playback progress, and
// announces a pause or resume a report made. The clock judges each report
// against the one before, so a replayed or stale one must not reach it. The
// announcement can wait on the database or the event bus, so it comes second,
// or a later report could reach the clock first.
func (h *PlaybackHandler) noteProgressReceipt(ctx context.Context, record *playback.AttemptRecordV3, sample playback.ProgressSampleV3, receipt playback.ProgressReceiptV3) {
	if receipt.Outcome == playback.ProgressAppliedV3 {
		h.touchPositionProgress(record, sample)
	}
	h.publishSequencedPause(ctx, record.SessionID, receipt.Lifecycle)
}

// touchPositionProgress counts an accepted report as playback progress when it
// shows a play sent as one response moving forward, whether or not this server
// holds the session.
func (h *PlaybackHandler) touchPositionProgress(record *playback.AttemptRecordV3, sample playback.ProgressSampleV3) {
	plan := &record.CurrentPlan
	if plan.Delivery != playback.DeliveryOriginalHTTPV3 && plan.Delivery != playback.DeliveryRemuxProgressiveV3 {
		return
	}
	report := playback.PositionReport{Position: sample.Position, Paused: sample.IsPaused}
	if plan.Source.DurationSeconds != nil {
		report.Runtime = *plan.Source.DurationSeconds
	}
	h.sessionMgr.TouchPosition(record.SessionID, report)
}

// lifecycleWriteTimeout bounds the lifecycle work a start or a progress
// report does inline, so a stalled database or event bus delays the request
// by at most this much.
const lifecycleWriteTimeout = 5 * time.Second

// lifecycleContext outlives the request (a client that disconnects right
// after a start or a pause still gets it recorded) but not the bound.
func lifecycleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), lifecycleWriteTimeout)
}

// recordEnd writes an end's admin history row through the lifecycle, and
// announces the end when it is the one that stopped an announced session.
// It reports handled false when this server keeps no lifecycle, so the
// caller writes the history row the old way, and the write's error.
func (h *PlaybackHandler) recordEnd(ctx context.Context, session *playback.Session, entry AdminPlaybackHistoryEntry) (handled bool, _ error) {
	store, ok := h.AdminStore.(playbackLifecycleStore)
	if !ok || lifecycleIDParam(session.ID) == nil {
		return false, nil
	}
	t, won, err := store.RecordEnd(ctx, entry, sessionFrontend(session))
	if err != nil {
		slog.ErrorContext(ctx, "failed to record admin history", "component", "api", "session", session.ID, "error", err)
		return true, err
	}
	if !won {
		return true, nil
	}
	if _, ready := h.lifecycleEventsReady(); !ready {
		return true, nil
	}
	sessionID := session.ID
	baseCtx := context.WithoutCancel(ctx)
	h.enqueueLifecyclePublish(func() {
		pubCtx, pubCancel := lifecycleContext(baseCtx)
		defer pubCancel()
		view := PlaybackLifecycleEventView{Transition: t}
		if history, err := h.LifecycleViews.ReadAdminPlaybackHistoryEntry(pubCtx, sessionID); err != nil {
			slog.WarnContext(pubCtx, "failed to read an ended session's history", "component", "api", "session", sessionID, "error", err)
		} else {
			view.History = history
		}
		h.publishLifecycleView(pubCtx, view)
	})
	return true, nil
}

// sessionFrontend names the surface a session started from, for the
// lifecycle row an end leaves when its start was never recorded.
func sessionFrontend(session *playback.Session) string {
	if session.IsJellyfinCompat {
		return LifecycleFrontendJellyfin
	}
	return LifecycleFrontendNative
}

func (h *PlaybackHandler) publishLifecycle(ctx context.Context, t LifecycleTransition, detached json.RawMessage) {
	query := PlaybackSessionsQuery{SessionID: t.SessionID, Detached: detached}
	view := PlaybackLifecycleEventView{Transition: t}
	sessions, err := h.LifecycleViews.ReadAdminPlaybackSessions(ctx, query, "", 1)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "failed to read a session for its lifecycle event", "component", "api", "session", t.SessionID, "error", err)
	case len(sessions) > 0 && sessions[0].SessionID == t.SessionID:
		view.Session = &sessions[0]
		// The row's own number can trail this transition (the sync row is
		// older); the event says which transition it is.
		view.Session.LifecycleSeq = &t.Seq
		if paused := t.State == LifecyclePaused; paused != view.Session.IsPaused {
			// The row's position predates this pause or resume.
			view.Session.PositionUpdatedAt = nil
			view.Session.IsPaused = paused
		}
	}
	h.publishLifecycleView(ctx, view)
}

func (h *PlaybackHandler) publishLifecycleView(ctx context.Context, view PlaybackLifecycleEventView) {
	t := view.Transition
	event := t.eventName()
	opts := evt.PublishOptions{
		AdminOnly: true,
		EventID:   "playback-lifecycle:" + strconv.FormatInt(t.Seq, 10),
	}
	if view.Session != nil {
		opts.EpisodeFileItem = view.Session.EpisodeFileItem
	}
	if err := h.EventsHub.PublishJSON(ctx, evt.ChannelSessions, event, h.LifecycleEncoder.EncodePlaybackLifecycleEvent(view), opts); err != nil {
		slog.WarnContext(ctx, "failed to publish a playback lifecycle event", "component", "api", "session", t.SessionID, "event", event, "error", err)
	}
}

// liveSessionSQL is what a live session read selects for the columns the
// lifecycle row can override, and the join that brings that row in.
type liveSessionSQL struct {
	seq, join, paused, positionUpdatedAt string
}

// liveSessionProjection reads a session's pause state and lifecycle_seq from
// its lifecycle row in the native projection, and from the sync row otherwise.
func liveSessionProjection(lifecycle bool) liveSessionSQL {
	if !lifecycle {
		return liveSessionSQL{seq: "NULL::bigint", paused: "COALESCE(s.is_paused, FALSE)", positionUpdatedAt: "s.position_updated_at"}
	}
	return liveSessionSQL{
		seq:    "lc.seq",
		join:   " LEFT JOIN playback_session_lifecycle lc ON lc.session_id::text = s.session_id",
		paused: "CASE WHEN lc.state IN ('playing', 'paused') THEN lc.state = 'paused' ELSE COALESCE(s.is_paused, FALSE) END",
		// A pause or resume reaches the lifecycle row (stamping its
		// updated_at) before the next sync rewrites the position, so until
		// then the position's time predates the reported state, even when a
		// pause and a resume both land between two syncs. Extrapolating a
		// resume from it would count the pause as playback.
		positionUpdatedAt: `CASE WHEN lc.state IN ('playing', 'paused') AND (
			(lc.state = 'paused') IS DISTINCT FROM COALESCE(s.is_paused, FALSE) OR s.position_updated_at < lc.updated_at)
			THEN NULL ELSE s.position_updated_at END`,
	}
}
