package handlers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// The lifecycle sweep ends sessions no API server holds in memory: one whose
// server died or restarted while its client went away, or whose end was
// interrupted before it recorded history. A live row a server keeps syncing
// means that server's own reaper decides; otherwise the sweep ends an idle
// session through the same durable claim the reaper uses, revalidated inside
// the claim, so a session that saw activity after the sweep looked keeps
// playing. docs/architecture/playback-lifecycle.md states the guarantee.

const (
	lifecycleSweepInterval = 15 * time.Second
	// A live row synced this recently means a server holds the session.
	lifecycleHeldGrace = 45 * time.Second
	// How long a session nobody holds may stay idle before it is ended:
	// the reaper's paused grace, and its idle floor for a remote transport
	// while playing, which also outlasts a rolling restart.
	lifecyclePlayingGrace = 5 * time.Minute
	lifecyclePausedGrace  = playback.DefaultPausedSessionGrace
	// An Audiobookshelf (beta) session nobody holds ends after the ABS
	// abandoned-session window.
	lifecycleABSGrace = 24 * time.Hour
	// An Audiobookshelf play a client only reports through its local
	// session ends this long after its last report. Such clients send no
	// stop, so silence is the only end there is.
	lifecycleReportedGrace = 90 * time.Second
	// Stopped rows are kept this long so a late start or pause for the
	// same session announces nothing: longer than an attempt's life.
	lifecycleTombstoneRetention = 25 * time.Hour
	lifecycleSweepBatch         = 100
)

// lifecycleCandidate is a live lifecycle row no server has synced lately.
type lifecycleCandidate struct {
	sessionID string
	frontend  string
	userID    int
	profileID string
	paused    bool
	activity  time.Time
	// stalled is a play that has made no playback progress anywhere for long
	// enough to end it, other than a native play whose last report was a pause.
	stalled      bool
	attemptFound bool
	attemptLive  bool
	finalized    bool
	noSample     bool
	// stop is the stop id, cause and note of the attempt's receipt.
	stop playback.StopReceiptV3
	// reported is an Audiobookshelf play a client only reports; the rest is
	// its row, which the end records.
	reported          bool
	reportedOpen      bool
	reportedPosition  float64
	reportedListening float64
	reportedStartedAt time.Time
	reportedLastSync  time.Time
}

// StartLifecycleSweep runs the sweep on every API server until ctx ends.
// Without a live session it runs only to drop old tombstones.
func (h *PlaybackHandler) StartLifecycleSweep(ctx context.Context, pool *pgxpool.Pool, queues *workpoll.Poller) {
	if h == nil || pool == nil || ctx == nil {
		return
	}
	h.startStopMarkerSweep(ctx, pool)
	live := queues.Watch(workpoll.Queue{
		Name:    "live_playback_sessions",
		HasWork: `EXISTS (SELECT 1 FROM playback_session_lifecycle WHERE state <> 'stopped')`,
		Every:   lifecycleSweepInterval,
	})
	go func() {
		// Servers start together after a deploy; spread their sweeps.
		jitter := time.Duration(time.Now().UnixNano() % int64(lifecycleSweepInterval))
		timer := time.NewTimer(lifecycleSweepInterval + jitter)
		defer timer.Stop()
		var unasked time.Time // when to sweep without a reason
		for {
			select {
			case <-ctx.Done():
				return
			case <-live.C:
			case <-timer.C:
				// Another server may end a session this one still holds, and
				// then no live row is left to signal it.
				if time.Now().Before(unasked) && len(h.heldNativeSessionIDs()) == 0 {
					timer.Reset(lifecycleSweepInterval)
					continue
				}
			}
			sweepCtx, cancel := context.WithTimeout(ctx, lifecycleSweepInterval)
			h.sweepLifecycle(sweepCtx, pool, time.Now())
			cancel()
			unasked = time.Now().Add(live.Interval)
			timer.Reset(lifecycleSweepInterval)
		}
	}()
}

func (h *PlaybackHandler) sweepLifecycle(ctx context.Context, pool *pgxpool.Pool, now time.Time) {
	if _, err := pool.Exec(ctx, `DELETE FROM playback_session_lifecycle WHERE state = 'stopped' AND updated_at < $1`,
		now.Add(-lifecycleTombstoneRetention)); err != nil {
		slog.WarnContext(ctx, "lifecycle tombstone cleanup failed", "component", "api", "error", err)
	}
	candidates, err := loadLifecycleCandidates(ctx, pool, now, h.lifecycleCursor)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle sweep failed", "component", "api", "error", err)
		return
	}
	var unheld []lifecycleCandidate
	var served []playback.Session
	for _, c := range candidates {
		if _, err := h.sessionMgr.GetSession(c.sessionID); err == nil {
			continue // held here: this server's reaper decides
		}
		unheld = append(unheld, c)
		if c.needsDelivery() {
			served = append(served, playback.Session{ID: c.sessionID, UserID: c.userID, ProfileID: c.profileID})
		}
	}
	// One lookup reads node delivery for every candidate a node can serve.
	// Without it they wait for the next sweep rather than expire on a guess.
	deliveries, err := h.deliveryActivity(ctx, served)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle sweep could not read node delivery", "component", "api", "sessions", len(served), "error", err)
	}
	saved := h.saveUnheldMedia(ctx, deliveries)
	for _, c := range unheld {
		if ctx.Err() != nil {
			// Out of time: the next sweep resumes at this candidate.
			return
		}
		delivery := deliveries[c.sessionID]
		if !c.needsDelivery() || (err == nil && (delivery.Media.IsZero() || saved[c.sessionID])) {
			h.sweepLifecycleCandidate(ctx, pool, c, delivery, now)
		}
		h.lifecycleCursor = c.sessionID
	}
	// Plays that go on, and ends that keep failing, stay candidates, so each
	// sweep takes the next page. They cannot keep it from the plays after them.
	// A short page is the last: the next sweep starts over.
	h.lifecycleCursor = ""
	if len(candidates) == lifecycleSweepBatch {
		h.lifecycleCursor = candidates[len(candidates)-1].sessionID
	}
	h.sweepPausedTimeouts(ctx, pool)
}

// needsDelivery reports whether a node can be sending c's media.
func (c lifecycleCandidate) needsDelivery() bool {
	return c.attemptLive || c.frontend == LifecycleFrontendJellyfin
}

// loadLifecycleCandidates reads the page of candidates after the given session
// id, or the first page for "". Pages go by id, which never changes: a play
// whose activity moved while the sweep went through them could otherwise keep
// it from ever starting over.
func loadLifecycleCandidates(ctx context.Context, pool *pgxpool.Pool, now time.Time, after string) ([]lifecycleCandidate, error) {
	rows, err := pool.Query(ctx, `
		WITH live AS (
			SELECT lc.session_id, lc.frontend, lc.user_id, lc.profile_id, lc.state = 'paused' AS paused,
				GREATEST(lc.updated_at, COALESCE(lc.activity_at, lc.updated_at), COALESCE(a.updated_at, lc.updated_at),
					COALESCE(r.last_sync_at, lc.updated_at)) AS activity,
				a.session_id IS NOT NULL AS attempt_found, a.session_id IS NOT NULL AND a.stopped_at IS NULL AS attempt_live,
				-- A native play whose last report was a pause is the paused timeout's.
				COALESCE(`+playback.SharedProgressSQL+` < NOW() - $8::interval, FALSE)
					AND NOT COALESCE((a.last_sample->>'is_paused')::boolean, FALSE)
					AND (lc.frontend <> 'native' OR (lc.state = 'playing' AND lc.updated_at <= NOW() - $10::interval)) AS stalled,
				a.last_sample IS NULL AS no_sample, COALESCE((a.stop_receipt->>'finalized')::boolean, FALSE) AS finalized, COALESCE(a.stop_receipt->>'stop_id', '') AS stop_id,
				COALESCE(a.stop_receipt->>'cause', '') AS stop_cause, COALESCE(a.stop_receipt->>'note', '') AS stop_note,
				r.id IS NOT NULL AS reported, r.id IS NOT NULL AND r.closed_at IS NULL AS reported_open,
				COALESCE(r.current_position_seconds, 0) AS reported_position, COALESCE(r.time_listening_seconds, 0)::double precision AS reported_listening,
				COALESCE(r.started_at, lc.started_at) AS reported_started_at, COALESCE(r.last_sync_at, lc.updated_at) AS reported_last_sync
			FROM playback_session_lifecycle lc
			LEFT JOIN playback_v3_attempts a ON a.session_id = lc.session_id AND a.expires_at > $1
			LEFT JOIN abs_playback_sessions r ON lc.frontend = 'abs' AND r.id = lc.session_id::text AND r.client_session_id IS NOT NULL
			WHERE lc.state <> 'stopped' AND lc.updated_at < $2
			  AND NOT EXISTS (SELECT 1 FROM playback_sessions_sync s
				WHERE s.session_id = lc.session_id::text AND s.last_sync_at > $2)
		)
		-- Only rows the sweep can act on now: an attempt someone stopped, a
		-- native or Jellyfin play without playback progress, or a session idle past its grace.
		SELECT session_id::text, frontend, user_id, profile_id, paused, activity, stalled, attempt_found, attempt_live, no_sample, finalized, stop_id, stop_cause, stop_note,
			reported, reported_open, reported_position, reported_listening, reported_started_at, reported_last_sync
		FROM live
		WHERE ((attempt_found AND NOT attempt_live)
		   OR ((attempt_live OR frontend = 'jellyfin') AND stalled)
		   OR activity < $1 - CASE
				WHEN reported THEN $7::interval
				WHEN frontend = 'abs' THEN $3::interval
				WHEN paused THEN $4::interval
				ELSE $5::interval END)
		  AND ($9::text = '' OR session_id > NULLIF($9::text, '')::uuid)
		ORDER BY live.session_id
		LIMIT $6`, now, now.Add(-lifecycleHeldGrace), lifecycleABSGrace, lifecyclePausedGrace, lifecyclePlayingGrace, lifecycleSweepBatch,
		lifecycleReportedGrace, playback.NoProgressSessionGrace+playback.SharedProgressMargin, after, playback.ResumeProgressGrace)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (lifecycleCandidate, error) {
		var c lifecycleCandidate
		err := row.Scan(&c.sessionID, &c.frontend, &c.userID, &c.profileID, &c.paused, &c.activity, &c.stalled,
			&c.attemptFound, &c.attemptLive, &c.noSample, &c.finalized, &c.stop.StopID, &c.stop.Cause, &c.stop.Note,
			&c.reported, &c.reportedOpen, &c.reportedPosition, &c.reportedListening, &c.reportedStartedAt, &c.reportedLastSync)
		return c, err
	})
}

func (h *PlaybackHandler) sweepLifecycleCandidate(ctx context.Context, pool *pgxpool.Pool, c lifecycleCandidate, delivered playback.NodeDelivery, now time.Time) {
	grace := lifecyclePlayingGrace
	if c.paused {
		grace = lifecyclePausedGrace
	}
	idleBefore := now.Add(-grace)
	switch {
	case c.attemptLive:
		h.expireIdleNativeSession(ctx, c, delivered, idleBefore)
	case c.attemptFound && !c.finalized:
		h.finishInterruptedNativeEnd(ctx, c.sessionID)
	case c.attemptFound:
		// The attempt's end was finalized without stopping the lifecycle
		// (its writer failed, or ended before the upgrade): record it now.
		// The start offset alone cannot establish completion on a retry.
		if c.noSample {
			ctx = h.withNativeStop(ctx, nil, c.sessionID, c.stop)
		}
		h.endLifecycleFromFacts(ctx, pool, c.sessionID, endForStop(c.sessionID, c.stop), now)
	case c.frontend == LifecycleFrontendJellyfin:
		h.expireIdleJellyfinSession(ctx, pool, c, delivered, idleBefore, now)
	case c.reported:
		if c.activity.Before(now.Add(-lifecycleReportedGrace)) {
			h.endReportedPlay(ctx, pool, c, now)
		}
	case c.frontend == LifecycleFrontendABS:
		if c.activity.Before(now.Add(-lifecycleABSGrace)) {
			h.endLifecycleFromFacts(ctx, pool, c.sessionID, playbackEnd{Reason: PlaybackEndExpired}, now)
		}
	case c.activity.Before(idleBefore):
		// A native session whose attempt is gone (expired and cleaned up).
		h.endLifecycleFromFacts(ctx, pool, c.sessionID, playbackEnd{Reason: PlaybackEndExpired}, now)
	}
}

// expireIdleNativeSession ends a native session no server holds once its
// client and its media have both been idle past the grace, or once it has made
// no playback progress for NoProgressSessionGrace, however often its client
// reports, unless its last report was a pause.
func (h *PlaybackHandler) expireIdleNativeSession(ctx context.Context, c lifecycleCandidate, delivered playback.NodeDelivery, idleBefore time.Time) {
	shared, hasShared := h.PlanStoreV3.(playback.SharedProgressStore)
	if delivered.Media.After(idleBefore) {
		return
	}
	// A client that lost contact can recover from an ordinary idle expiry.
	// Only a client still in contact needs the terminal stalled response.
	if delivered.Contact.After(idleBefore) || c.activity.After(idleBefore) {
		if !c.stalled || !hasShared {
			return
		}
		ended, err := shared.ExpireStalled(ctx, c.sessionID, stalledStopID(c.sessionID))
		if err != nil {
			slog.WarnContext(ctx, "lifecycle sweep could not check a stalled session", "component", "api", "session", c.sessionID, "error", err)
			return
		}
		if ended {
			h.finishExpiredNativeSession(ctx, c.sessionID)
		}
		return
	}
	expirer, ok := h.PlanStoreV3.(interface {
		ExpireIdleAttempt(ctx context.Context, sessionID, stopID string, idleBefore time.Time) (bool, error)
	})
	if !ok {
		return
	}
	stopped, err := expirer.ExpireIdleAttempt(ctx, c.sessionID, expiredStopID(c.sessionID), idleBefore)
	if err != nil || !stopped {
		if err != nil {
			slog.WarnContext(ctx, "lifecycle sweep could not expire an idle session", "component", "api", "session", c.sessionID, "error", err)
		}
		return
	}
	h.finishExpiredNativeSession(ctx, c.sessionID)
}

// saveUnheldMedia records the page's node deliveries in one call. Defer any
// claim for a play whose delivery could not be saved until a later sweep.
func (h *PlaybackHandler) saveUnheldMedia(ctx context.Context, deliveries map[string]playback.NodeDelivery) map[string]bool {
	shared, ok := h.PlanStoreV3.(playback.SharedProgressStore)
	if !ok || len(deliveries) == 0 {
		return nil
	}
	ages := make(map[string]time.Duration)
	for id, delivery := range deliveries {
		if !delivery.Media.IsZero() {
			ages[id] = max(time.Since(delivery.Media), 0)
		}
	}
	if len(ages) == 0 {
		return nil
	}
	saved, err := shared.SaveProgress(ctx, ages)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle sweep could not record node media", "component", "api", "error", err)
		return nil
	}
	return saved
}

// finishExpiredNativeSession finishes a session the sweep's claim ended. Only
// such a session loses its tokens: one that saw progress after the sweep
// looked keeps playing.
func (h *PlaybackHandler) finishExpiredNativeSession(ctx context.Context, sessionID string) {
	h.StreamDeny.Deny(ctx, sessionID)
	slog.InfoContext(ctx, "expired a playback session no server holds", "component", "api", "session", sessionID, "playback_session_id", sessionID)
	h.finishInterruptedNativeEnd(ctx, sessionID)
}

// deliveryActivity reads when nodes last served each session's client.
func (h *PlaybackHandler) deliveryActivity(ctx context.Context, sessions []playback.Session) (map[string]playback.NodeDelivery, error) {
	reader, ok := h.sessionMgr.(interface {
		DeliveryActivity(context.Context, []playback.Session) (map[string]playback.NodeDelivery, error)
	})
	if !ok || len(sessions) == 0 {
		return nil, nil
	}
	return reader.DeliveryActivity(ctx, sessions)
}

// backOffLifecycleEnd puts off the next try at an end that could not be
// recorded until the row has been idle for a grace again. activity_at is
// otherwise the play's progress, and this play is already over.
func backOffLifecycleEnd(ctx context.Context, pool *pgxpool.Pool, sessionID string, at time.Time) {
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET activity_at = GREATEST(activity_at, $2) WHERE session_id = $1`,
		sessionID, at); err != nil {
		slog.WarnContext(ctx, "lifecycle sweep could not put off a session's end", "component", "api", "session", sessionID, "error", err)
	}
}

// finishInterruptedNativeEnd finalizes a stopped attempt nobody finished,
// once its finalization lease is free, from the attempt row.
func (h *PlaybackHandler) finishInterruptedNativeEnd(ctx context.Context, sessionID string) {
	store, ok := h.PlanStoreV3.(playback.ProgressStoreV3)
	if !ok {
		return
	}
	record, err := h.PlanStoreV3.GetAttempt(ctx, sessionID)
	if err != nil || record.StoppedAt == nil {
		return
	}
	if !claimStopFinalization(ctx, store, sessionID, record.StopID) {
		return
	}
	receipt, _, err := store.StopAttempt(ctx, sessionID, record.StopID, nil, playback.StopMetadata{})
	if err != nil {
		return
	}
	historyID, err := h.finishStop(ctx, record, sessionID, receipt)
	if err != nil {
		// Left unfinalized: the lease lapses and a later sweep retries.
		slog.WarnContext(ctx, "lifecycle sweep could not finish a session's end", "component", "api", "session", sessionID, "error", err)
		return
	}
	claim := nativeEndClaim{store: store, record: record, receipt: receipt, owned: true}
	claim.finish(ctx, sessionID, historyID)
	h.forgetProgressSideEffectLock(sessionID)
}

// expireIdleJellyfinSession ends a Jellyfin play no server holds through the
// shared compatibility expiry claim, which marks its play row terminal so no
// report revives it.
func (h *PlaybackHandler) expireIdleJellyfinSession(ctx context.Context, pool *pgxpool.Pool, c lifecycleCandidate, delivered playback.NodeDelivery, idleBefore, now time.Time) {
	if delivered.Media.After(idleBefore) {
		return
	}
	inContact := c.activity.After(idleBefore) || delivered.Contact.After(idleBefore)
	if inContact && !c.stalled {
		return
	}
	claimer, ok := h.sessionMgr.(interface {
		ClaimCompatExpiry(context.Context, []playback.SessionExpiryCandidate) (map[string]bool, bool, error)
	})
	if !ok {
		return
	}
	claim := func(byProgress bool) (bool, error) {
		claimed, configured, err := claimer.ClaimCompatExpiry(ctx, []playback.SessionExpiryCandidate{{
			Session:        playback.Session{ID: c.sessionID, UserID: c.userID, ProfileID: c.profileID},
			InactiveBefore: idleBefore,
			ByProgress:     byProgress,
		}})
		return !configured || claimed[c.sessionID], err
	}
	// As for a native play, one whose client went quiet too is an ordinary
	// idle expiry, whatever its progress. A client's pings reach only the
	// play's own row, so the claim decides whether it went quiet. One still
	// in contact can end for its missing progress.
	end := playbackEnd{Reason: PlaybackEndExpired}
	var claimed bool
	var err error
	if !inContact {
		claimed, err = claim(false)
	}
	if err == nil && !claimed && c.stalled {
		end.Cause = playback.EndCauseNoProgress
		claimed, err = claim(true)
	}
	if err != nil {
		slog.WarnContext(ctx, "lifecycle sweep could not claim a Jellyfin expiry", "component", "api", "session", c.sessionID, "error", err)
		return
	}
	if !claimed {
		// Media or a report arrived, and the play goes on. It is not recorded
		// here: activity_at is the play's progress, which a report alone may
		// not show, and the server that saw any progress saves it.
		return
	}
	h.endLifecycleFromFacts(ctx, pool, c.sessionID, end, now)
}

// endLifecycleFromFacts records the end of a session nothing richer is left
// for: the row it recorded when it started, at the last position the shared
// state knows.
//
// A history write that fails leaves the session live, so a later sweep
// retries it and keeps the row once the cause is fixed. The failure counts
// as activity at now, so a session the sweep selects by idleness waits a
// full grace before the next try instead of failing every sweep. (A session
// whose attempt is stopped is selected regardless of activity until the
// attempt row expires.)
func (h *PlaybackHandler) endLifecycleFromFacts(ctx context.Context, pool *pgxpool.Pool, sessionID string, end playbackEnd, now time.Time) {
	h.endLifecycleWith(ctx, pool, sessionID, end, now, nil)
}

// endReportedPlay ends an Audiobookshelf play a client only reported, once
// no report arrived for lifecycleReportedGrace. Closing its row is the claim
// to end it, made only while the row still has no later report, so a play
// whose report lands after the sweep looked goes on; its next report after
// the close starts a new play. A row already closed (by an end whose history
// write failed, a sign-out, or the stale-row cleaner) ends from what it holds.
// The history row records the play's position and the listening its reports
// credited.
func (h *PlaybackHandler) endReportedPlay(ctx context.Context, pool *pgxpool.Pool, c lifecycleCandidate, now time.Time) {
	if c.reportedOpen {
		// The row's report times are the database's, so the claim's cutoff is
		// too: an API server whose clock runs ahead must not end a live play.
		tag, err := pool.Exec(ctx, `UPDATE abs_playback_sessions SET closed_at = now()
			WHERE id = $1 AND closed_at IS NULL AND last_sync_at < now() - make_interval(secs => $2)`,
			c.sessionID, lifecycleReportedGrace.Seconds())
		if err != nil {
			slog.WarnContext(ctx, "lifecycle sweep could not close a reported Audiobookshelf play", "component", "api", "session", c.sessionID, "error", err)
			return
		}
		if tag.RowsAffected() == 0 {
			return
		}
	}
	h.endLifecycleWith(ctx, pool, c.sessionID, playbackEnd{Reason: PlaybackEndExpired}, now, func(session *playback.Session) {
		// The start row holds the position the play began at; a seek since
		// would make it differ from the end position less the listening.
		start := session.Position
		session.Position = c.reportedPosition
		session.Watch.Credit(c.reportedPosition, c.reportedListening, c.reportedStartedAt, c.reportedLastSync)
		session.Watch.StartPosition = start
	})
}

// endLifecycleWith is endLifecycleFromFacts with the session's facts
// completed by fill, when it is not nil.
func (h *PlaybackHandler) endLifecycleWith(ctx context.Context, pool *pgxpool.Pool, sessionID string, end playbackEnd, now time.Time, fill func(*playback.Session)) {
	var session *playback.Session
	var fromLiveRow bool
	var err error
	if originReader, ok := h.AdminStore.(liveSessionOriginReader); ok {
		session, fromLiveRow, err = originReader.LiveSessionWithOrigin(ctx, sessionID)
	} else {
		reader, ok := h.AdminStore.(liveSessionReader)
		if !ok {
			return
		}
		session, err = reader.LiveSession(ctx, sessionID)
	}
	if err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			slog.WarnContext(ctx, "lifecycle sweep could not read a session's start", "component", "api", "session", sessionID, "error", err)
		}
		return
	}
	// Without the attempt, the subtitle is the one the row last synced, and
	// counts from then, or from the play's start when the row has no sync
	// time: a finalization that ended later keeps its own.
	subtitleAt := session.UpdatedAt
	if subtitleAt.IsZero() {
		subtitleAt = session.StartedAt
	}
	// The attempt's last accepted sample is the play's position, including a
	// seek back past where the shared row last saw it.
	if record, err := h.PlanStoreV3.GetAttempt(ctx, sessionID); err == nil && record != nil {
		if record.LastSample != nil {
			session.Position = record.LastSample.Position
		}
		// The start row holds the delivery the play began with; the attempt
		// holds the plan and frozen recipe its last replan committed.
		if record.CurrentPlanID != "" {
			applyAttemptPlanFacts(session, record, fromLiveRow)
			subtitleAt = time.Time{}
		}
	}
	if fill != nil {
		fill(session)
	} else if watch, ok := h.savedWatch(ctx, sessionID); ok {
		// The shared row carries no measurement; the lifecycle row holds
		// the one the play's last live copy saved. A reported play's fill
		// credits its own listening instead.
		session.Watch.Restore(watch)
	}
	if err := h.recordAdminEnd(ctx, session, end, subtitleAt); err != nil {
		backOffLifecycleEnd(ctx, pool, sessionID, now)
	}
}
