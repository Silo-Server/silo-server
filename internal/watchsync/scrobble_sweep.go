package watchsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// endedScrobbleWindow is how long after a play ended the sweep may still
	// tell a provider that keeps the pause. Such a provider files an event when
	// it receives it, so a late one would record the play at the wrong time.
	endedScrobbleWindow = time.Hour
	// endedLifecycleRetention is longer than an ended play's lifecycle row is
	// kept (lifecycleTombstoneRetention in internal/api/handlers).
	endedLifecycleRetention = 26 * time.Hour
	// OpenScrobbleResweepDelay is when to sweep again after a server start. A
	// play the restart cut off ends once it has been idle for up to 30 minutes
	// (the lifecycle sweep's paused grace), which must fall inside
	// endedScrobbleWindow by then.
	OpenScrobbleResweepDelay = 35 * time.Minute

	scrobbleSweepLockClass = 0x57535357
)

// scrobbleSweepStore is what SweepOpenScrobbles stores and reads.
type scrobbleSweepStore interface {
	// withScrobbleSweepLock runs fn while no other server sweeps, waiting for
	// one that does until ctx ends.
	withScrobbleSweepLock(ctx context.Context, fn func(context.Context) error) error
	// listEndedScrobbles returns the open scrobble sessions whose play has
	// ended and that can be sent now: their connection scrobbles and is not
	// rate limited. A play still live on any server is not returned.
	//
	// keepers names the providers that keep a pause. For them it returns only
	// plays that ended within endedScrobbleWindow and whose title was not
	// started again since. mirrors names the providers that may show live
	// sessions and drop one only on its stop. For them it returns every ended
	// play, however old, but one whose title was started again waits until
	// that newer play is over too. A keeper's undelivered stop of a finished
	// play follows the same rule when watched export is off, because nothing
	// else would report the watch.
	//
	// It keeps each play's end as its session's updated_at, because the
	// lifecycle row that holds the end is pruned after a day.
	listEndedScrobbles(ctx context.Context, keepers, mirrors []string) ([]ScrobbleSession, error)
	// canSweepScrobble reports whether session, listed earlier, may still be
	// sent to conn. A play of the title that began or resumed since the
	// listing rules it out: the event would report the wrong position.
	canSweepScrobble(ctx context.Context, session ScrobbleSession, conn Connection) (bool, error)
	// latestReport returns what the connection's newest play of session's title
	// last reported, and whether the connection was told about the play
	// resumeSessionID.
	latestReport(ctx context.Context, session ScrobbleSession, resumeSessionID string) (latest ScrobbleSession, told bool, err error)
	// recordSweptScrobble stores the outcome of sending session as action. It
	// leaves updated_at, the play's end, alone, so a later attempt still dates
	// the event to the play.
	recordSweptScrobble(ctx context.Context, session ScrobbleSession, action, lastError string, stopSentAt *time.Time) error
	// dateConfirmedScrobble puts the play's end back as session's updated_at
	// after a confirmed delivery used it as its lease.
	dateConfirmedScrobble(ctx context.Context, session ScrobbleSession) error
}

func (r *PostgresRepository) withScrobbleSweepLock(ctx context.Context, fn func(context.Context) error) error {
	_, err := r.withConnectionLock(ctx, &r.scrobbleSweepLock, "all connections", true, fn)
	return err
}

// lifecycleIDSQL is scrobble session alias's key in playback_session_lifecycle.
// It casts the text side, because casting the lifecycle's UUID would hide its
// primary key from the planner.
func lifecycleIDSQL(alias string) string {
	return `CASE WHEN ` + alias + `.playback_session_id ~ '^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$'
		THEN ` + alias + `.playback_session_id::uuid END`
}

// viewingPlaysSQL selects each viewing that moved between screens, once per
// screen: a is the screen's attempt and m its lifecycle row. Such a viewing
// keeps one scrobble session, under the ID of its first screen's play, whose
// own lifecycle ends when it hands over.
const viewingPlaysSQL = `
	SELECT h.viewing_id::text FROM playback_remote_history h
	JOIN playback_v3_attempts a USING (user_id, profile_id, playback_attempt_id)
	LEFT JOIN playback_session_lifecycle m ON m.session_id = a.session_id`

// LiveViewingsSQL selects the viewings with a screen that is still playing. A
// screen whose start was not recorded goes by its attempt.
const LiveViewingsSQL = viewingPlaysSQL + `
	WHERE (m.state <> 'stopped' OR (m.session_id IS NULL AND a.stopped_at IS NULL AND a.expires_at > now()))`

// unsettledViewingsSQL selects the viewings with a screen that is still
// playing, or that ended so recently that its end may still be on its way.
// $1 is confirmedStopLease.
const unsettledViewingsSQL = LiveViewingsSQL + ` OR m.updated_at >= now() - $1::interval`

// otherPlaySQL selects the other plays of session s's title on its connection.
var otherPlaySQL = `
	SELECT 1 FROM watch_provider_scrobble_sessions n
	LEFT JOIN playback_session_lifecycle nl ON nl.session_id = ` + lifecycleIDSQL("n") + `
	WHERE n.connection_id = s.connection_id AND n.media_item_id = s.media_item_id
		AND n.playback_session_id <> s.playback_session_id`

// newerPlaySQL narrows otherPlaySQL to plays that started later.
var newerPlaySQL = otherPlaySQL + ` AND n.started_at > s.started_at`

// unsettledPlaySQL selects the other plays of session s's title on its
// connection that are live, or that ended so recently that their own end may
// still be on its way. One that started earlier counts too: the viewer can
// resume it after s ended. $1 is confirmedStopLease and $2
// endedLifecycleRetention.
var unsettledPlaySQL = otherPlaySQL + `
		AND (n.playback_session_id IN (` + unsettledViewingsSQL + `)
			OR NOT CASE WHEN nl.session_id IS NULL
				THEN n.stop_sent_at IS NOT NULL OR n.updated_at < now() - $2::interval
				ELSE nl.state = 'stopped' AND nl.updated_at < now() - $1::interval END)`

func (r *PostgresRepository) listEndedScrobbles(ctx context.Context, keepers, mirrors []string) ([]ScrobbleSession, error) {
	rows, err := r.pool.Query(ctx, `
		WITH ended AS MATERIALIZED (
			SELECT s.playback_session_id, s.connection_id, s.media_item_id, s.started_at,
				GREATEST(COALESCE(lc.updated_at, s.updated_at), (SELECT max(m.updated_at) FROM playback_remote_history h
					JOIN playback_v3_attempts a USING (user_id, profile_id, playback_attempt_id)
					JOIN playback_session_lifecycle m ON m.session_id = a.session_id
					WHERE h.viewing_id = `+lifecycleIDSQL("s")+`)) AS ended_at, rule.after_newer
			FROM watch_provider_scrobble_sessions s
			JOIN watch_provider_connections c ON c.id = s.connection_id
			CROSS JOIN LATERAL (SELECT c.provider = ANY($4::text[])
				OR (s.completed AND s.last_action = 'stop' AND NOT c.export_watched_enabled) AS after_newer) rule
			LEFT JOIN playback_session_lifecycle lc ON lc.session_id = `+lifecycleIDSQL("s")+`
			WHERE s.stop_sent_at IS NULL
				AND s.last_action NOT IN (`+reservedScrobbleActions+`)
				AND c.provider = ANY($3::text[] || $4::text[])
				AND c.scrobble_enabled AND (c.rate_limited_until IS NULL OR c.rate_limited_until <= now())
				-- The server that ended the play may still be telling the provider.
				AND s.updated_at < now() - $1::interval
				AND ((lc.state = 'stopped' AND lc.updated_at < now() - $1::interval)
					-- The row of an ended play is pruned after a day.
					OR (lc.session_id IS NULL AND s.updated_at < now() - $2::interval))
				AND s.playback_session_id NOT IN (`+unsettledViewingsSQL+`)
				AND (rule.after_newer OR lc.session_id IS NOT NULL)
			FOR UPDATE OF s SKIP LOCKED
		), due AS (
			-- Apart from the scan above, so it looks up newer plays only for
			-- the few sessions that ended.
			SELECT s.playback_session_id, s.connection_id, s.ended_at, EXISTS (`+newerPlaySQL+`) AS superseded
			FROM ended s
			WHERE NOT EXISTS (`+unsettledPlaySQL+`)
				AND (s.after_newer OR (s.ended_at >= now() - $5::interval AND NOT EXISTS (`+newerPlaySQL+`)))
		), dated AS (
			UPDATE watch_provider_scrobble_sessions s
			SET updated_at = e.ended_at
			FROM due e
			WHERE s.playback_session_id = e.playback_session_id AND s.connection_id = e.connection_id
			RETURNING s.*, e.superseded
		)
		SELECT playback_session_id, connection_id::text, media_item_id, provider_item_key, kind,
			imdb_id, tmdb_id, tvdb_id, series_imdb_id, series_tmdb_id, series_tvdb_id,
			season_number, episode_number, history_id, started_at, last_progress,
			duration_seconds, completed, last_action, stop_sent_at, last_error, party_provider_account_id,
			updated_at, superseded
		FROM dated
		ORDER BY started_at ASC
	`, confirmedStopLease, endedLifecycleRetention, keepers, mirrors, endedScrobbleWindow)
	if err != nil {
		return nil, fmt.Errorf("list ended scrobble sessions: %w", err)
	}
	defer rows.Close()
	var sessions []ScrobbleSession
	for rows.Next() {
		var session ScrobbleSession
		if err := rows.Scan(
			&session.PlaybackSessionID,
			&session.ConnectionID,
			&session.MediaItemID,
			&session.ProviderItemKey,
			&session.Kind,
			&session.IMDbID,
			&session.TMDBID,
			&session.TVDBID,
			&session.SeriesIMDbID,
			&session.SeriesTMDBID,
			&session.SeriesTVDBID,
			&session.SeasonNumber,
			&session.EpisodeNumber,
			&session.HistoryID,
			&session.StartedAt,
			&session.LastProgress,
			&session.DurationSeconds,
			&session.Completed,
			&session.LastAction,
			&session.StopSentAt,
			&session.LastError,
			&session.PartyProviderAccountID,
			&session.EndedAt,
			&session.Superseded,
		); err != nil {
			return nil, fmt.Errorf("scan ended scrobble session: %w", err)
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate ended scrobble sessions: %w", err)
	}
	return sessions, nil
}

func (r *PostgresRepository) canSweepScrobble(ctx context.Context, session ScrobbleSession, conn Connection) (bool, error) {
	var open bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM watch_provider_scrobble_sessions s
		WHERE s.playback_session_id = $3 AND s.connection_id = $4::uuid AND s.stop_sent_at IS NULL
			AND s.playback_session_id NOT IN (`+unsettledViewingsSQL+`)
			AND NOT EXISTS (`+unsettledPlaySQL+`)
			AND ($5 OR NOT EXISTS (`+newerPlaySQL+`))
	)`, confirmedStopLease, endedLifecycleRetention, session.PlaybackSessionID, session.ConnectionID, session.Superseded).Scan(&open); err != nil {
		return false, fmt.Errorf("check ended scrobble session: %w", err)
	}
	if !open {
		return false, nil
	}
	return r.canDispatchScrobble(ctx, session.PlaybackSessionID, conn)
}

func (r *PostgresRepository) latestReport(ctx context.Context, session ScrobbleSession, resumeSessionID string) (latest ScrobbleSession, told bool, err error) {
	latest = session
	// A Watch Party play belongs to the account it started with, which never
	// heard of it when its start was abandoned. A Jellyfin client's position is
	// saved under its own play ID.
	err = r.pool.QueryRow(ctx, `
		WITH plays AS (
			SELECT p.* FROM watch_provider_scrobble_sessions p JOIN watch_provider_connections c ON c.id = p.connection_id
			WHERE p.connection_id = $1::uuid AND p.media_item_id = $2
				AND (p.party_provider_account_id IS NULL OR p.party_provider_account_id = c.provider_account_id)
				AND p.last_action NOT IN ('party_start_pending', 'party_stop_abandoned')
		)
		SELECT n.last_progress, n.duration_seconds, n.completed, EXISTS (
			SELECT 1 FROM plays t WHERE t.playback_session_id = $3
				OR t.playback_session_id IN (`+viewingPlaysSQL+` WHERE a.session_id::text = $3)
				OR t.playback_session_id = (SELECT j.data->>'UpstreamSessionID' FROM jellycompat_playback_sessions j WHERE j.id = $3))
		FROM plays n
		ORDER BY n.started_at DESC LIMIT 1
	`, session.ConnectionID, session.MediaItemID, resumeSessionID).Scan(&latest.LastProgress, &latest.DurationSeconds, &latest.Completed, &told)
	if errors.Is(err, pgx.ErrNoRows) {
		return session, false, nil
	}
	if err != nil {
		return session, false, fmt.Errorf("read the latest report of a title: %w", err)
	}
	return latest, told, nil
}

func (r *PostgresRepository) recordSweptScrobble(ctx context.Context, session ScrobbleSession, action, lastError string, stopSentAt *time.Time) error {
	if _, err := r.pool.Exec(ctx, `
		UPDATE watch_provider_scrobble_sessions
		SET last_action = $3, last_progress = $4, last_error = $5, stop_sent_at = COALESCE($6, stop_sent_at), duration_seconds = $7
		WHERE playback_session_id = $1 AND connection_id = $2::uuid
			AND last_action NOT IN (`+reservedScrobbleActions+`)
	`, session.PlaybackSessionID, session.ConnectionID, action, session.LastProgress, lastError, stopSentAt, session.DurationSeconds); err != nil {
		return fmt.Errorf("record swept scrobble session: %w", err)
	}
	return nil
}

func (r *PostgresRepository) dateConfirmedScrobble(ctx context.Context, session ScrobbleSession) error {
	if _, err := r.pool.Exec(ctx, `
		UPDATE watch_provider_scrobble_sessions SET updated_at = $3
		WHERE playback_session_id = $1 AND connection_id = $2::uuid AND last_action = 'stop_confirmed'
	`, session.PlaybackSessionID, session.ConnectionID, session.EndedAt); err != nil {
		return fmt.Errorf("date confirmed scrobble session: %w", err)
	}
	return nil
}

// SweepOpenScrobbles tells providers about plays that ended without them
// hearing of it: a stop or a last pause that was not delivered, or a play whose
// server died. It leaves live plays alone, so a play a restart cut off is
// reported by a sweep after it has ended; see OpenScrobbleResweepDelay.
func (s *Service) SweepOpenScrobbles(ctx context.Context) error {
	var reconciliationErr error
	pending, err := s.repo.ListPendingScrobbleReconciliations(ctx)
	if err != nil {
		reconciliationErr = err
	} else {
		for _, session := range pending {
			if err := s.reconcileScrobbleHistory(ctx, session); err != nil {
				reconciliationErr = errors.Join(reconciliationErr, err)
			}
		}
	}
	return errors.Join(reconciliationErr, s.repo.withScrobbleSweepLock(ctx, s.sweepEndedScrobbles))
}

func (s *Service) sweepEndedScrobbles(ctx context.Context) error {
	keepers, mirrors := s.scrobbleProviders()
	sessions, err := s.repo.listEndedScrobbles(ctx, keepers, mirrors)
	if err != nil {
		return err
	}
	// One title lookup covers every open session, so a slow catalog costs the
	// sweep one timeout, not one per session.
	mediaItemIDs := make([]string, 0, len(sessions))
	for _, session := range sessions {
		if session.MediaItemID != "" {
			mediaItemIDs = append(mediaItemIDs, session.MediaItemID)
		}
	}
	titles := s.mediaTitles(ctx, mediaItemIDs)
	var sweepErr error
	for _, session := range sessions {
		if err := ctx.Err(); err != nil {
			return errors.Join(sweepErr, err)
		}
		sweepErr = errors.Join(sweepErr, s.sweepScrobble(ctx, session, titles))
	}
	return sweepErr
}

// scrobbleProviders lists the registered providers that take scrobbles: those
// that keep the pause of an ended session, and those that must hear a stop for
// every session.
func (s *Service) scrobbleProviders() (keepers, mirrors []string) {
	keepers, mirrors = []string{}, []string{}
	for _, summary := range s.registry.List() {
		provider, ok := s.registry.Get(summary.Key)
		if !ok || !summary.Capabilities.ScrobblePlayback {
			continue
		}
		if stopsEndedSessions(provider) {
			mirrors = append(mirrors, summary.Key)
		} else {
			keepers = append(keepers, summary.Key)
		}
	}
	return keepers, mirrors
}

// sweepScrobble sends an ended session's provider what it still lacks. A
// failed delivery is kept on the session, not returned.
func (s *Service) sweepScrobble(ctx context.Context, session ScrobbleSession, titles map[string]MediaTitles) error {
	conn, ok, err := s.repo.GetConnectionByID(ctx, session.ConnectionID)
	if err != nil {
		return err
	}
	// An earlier session of this sweep may have met the rate limit.
	if !ok || !conn.ScrobbleEnabled || (conn.RateLimitedUntil != nil && conn.RateLimitedUntil.After(s.now())) {
		return nil
	}
	provider, ok := s.registry.Get(conn.Provider)
	if !ok || !provider.Capabilities().ScrobblePlayback {
		return nil
	}
	scrobbler, ok := provider.(Scrobbler)
	if !ok {
		return nil
	}
	action, session, err := s.sweptScrobble(ctx, conn, session, stopsEndedSessions(provider))
	if err != nil || action == "" {
		return err
	}
	event := scrobbleWithTitles(scrobbleEventFromSession(session, conn, session.EndedAt), titles)
	if session.PartyProviderAccountID != nil && action == scrobbleActionStop {
		if current, err := s.repo.canSweepScrobble(ctx, session, conn); err != nil || !current {
			return err
		}
		// Share the party stop lease with terminal playback and recovery.
		// A reconnect during setup must not redirect this session.
		call, cancel := context.WithTimeout(ctx, ConfirmedStopDispatchTimeout)
		defer cancel()
		// An error may come after the delivery, so date the session either way.
		err := s.dispatchScrobbleConfirmed(call, provider, scrobbler, conn, event, func() ScrobbleEvent { return event })
		return errors.Join(err, s.repo.dateConfirmedScrobble(ctx, session))
	}
	cfg, err := s.serverConfig(ctx, conn.Provider)
	if err == nil {
		conn, err = s.refreshConnectionIfNeeded(ctx, provider, cfg, conn)
	}
	if err != nil {
		return s.repo.recordSweptScrobble(ctx, session, action, err.Error(), nil)
	}
	// Earlier sessions and the refresh took time: the viewer may have opted
	// out, reconnected or started the title again, or a late stop arrived.
	if current, err := s.repo.canSweepScrobble(ctx, session, conn); err != nil || !current {
		return err
	}
	return s.sendSweptScrobble(ctx, scrobbler, cfg, conn, session, event, action)
}

func (s *Service) sendSweptScrobble(ctx context.Context, scrobbler Scrobbler, cfg ServerConfig, conn Connection, session ScrobbleSession, event ScrobbleEvent, action string) error {
	send := scrobbler.Stop
	if action == scrobbleActionPause {
		send = scrobbler.Pause
	}
	if err := send(ctx, cfg, conn, event); err != nil {
		err, persistErr := s.handleScrobbleError(ctx, conn, err)
		return errors.Join(persistErr, s.repo.recordSweptScrobble(ctx, session, action, err.Error(), nil))
	}
	if action == scrobbleActionPause {
		return s.repo.recordSweptScrobble(ctx, session, action, "", nil)
	}
	sentAt := s.now()
	if err := s.repo.recordSweptScrobble(ctx, session, action, "", &sentAt); err != nil {
		return err
	}
	if session.Completed && session.HistoryID != "" {
		return s.reconcileScrobbleHistory(ctx, session)
	}
	return nil
}

// sweptScrobble decides what to send for an ended session: the action, "" for
// nothing, and the session at the position to report. mirror is whether its
// provider must hear a stop for every session. As at an ordinary end, any other
// provider gets a pause, because a stop could mark the title watched.
func (s *Service) sweptScrobble(ctx context.Context, conn Connection, session ScrobbleSession, mirror bool) (action string, reported ScrobbleSession, err error) {
	action = scrobbleActionStop
	if !mirror && session.LastAction != scrobbleActionStop {
		if session.LastAction == scrobbleActionPause && session.LastError == "" {
			return "", session, nil // it already has the pause
		}
		action = scrobbleActionPause
	}
	if session.Superseded {
		if session.Completed {
			return action, session, nil // a finished play is sent as played to the end
		}
	} else if session.LastAction == scrobbleActionStop || session.LastAction == scrobbleActionPause {
		return action, session, nil
	}
	position, found, err := s.sweptPosition(ctx, conn, session)
	switch {
	case err != nil:
		return "", session, err
	case mirror || session.Superseded:
		// It must hear the end, so an unknown position is the last one it got.
	case !found || position.finished:
		// It has no session to end. An event would put an old position over a
		// newer one, or undo a finished title. Watched export carries a watch.
		return "", session, nil
	}
	session.LastProgress, session.DurationSeconds = position.seconds, position.duration
	return action, session, nil
}

// titlePosition is where a swept play is reported.
type titlePosition struct {
	seconds, duration float64
	// finished is true when the title was finished, which leaves nothing to
	// resume: seconds is 0.
	finished bool
}

// sweptPosition returns the profile's saved position in session's title. The
// session itself holds only where a play that was cut off last started or
// resumed, and a play whose title was started again holds a position the
// viewer has moved on from. The duration comes with the position, because a
// later play may have used an edition of another length.
//
// A position the connection was not told about is never returned: the viewer
// may have played the title again with scrobbling off. found is false then, and
// the position is the last one the connection got.
func (s *Service) sweptPosition(ctx context.Context, conn Connection, session ScrobbleSession) (position titlePosition, found bool, err error) {
	position = titlePosition{seconds: session.LastProgress, duration: session.DurationSeconds}
	if s.storeProvider == nil {
		return position, true, nil
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return position, false, fmt.Errorf("open user store: %w", err)
	}
	progress, err := store.GetProgress(ctx, conn.ProfileID, session.MediaItemID)
	if err != nil {
		return position, false, fmt.Errorf("read progress of an ended play: %w", err)
	}
	resumeSessionID := ""
	if progress != nil {
		resumeSessionID = progress.ResumeSessionID
	}
	latest, told, err := s.repo.latestReport(ctx, session, resumeSessionID)
	if err != nil {
		return position, false, err
	}
	if progress == nil || !told {
		position = titlePosition{seconds: latest.LastProgress, duration: latest.DurationSeconds, finished: latest.Completed}
		if latest.Completed {
			position.seconds = 0
		}
		// Too short a play saves no position. Its own is then the best there is.
		return position, progress == nil, nil
	}
	// Completed outlives a rewatch, which has a position again.
	position.seconds, position.finished = progress.PositionSeconds, progress.Completed && progress.PositionSeconds <= 0
	if progress.DurationSeconds > 0 {
		position.duration = progress.DurationSeconds
	}
	return position, true, nil
}
