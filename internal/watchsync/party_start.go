package watchsync

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// QueuePartyStart records exactly one submission per eligible connection
// before the first frame commits. Do not refresh credentials or call a
// provider while holding the playback and room locks.
func (s *Service) QueuePartyStart(ctx context.Context, tx pgx.Tx, event ScrobbleEvent) error {
	keys := s.registry.scrobbleKeys()
	if len(keys) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO watch_provider_scrobble_sessions (
			playback_session_id, connection_id, media_item_id, provider_item_key, kind,
			imdb_id, tmdb_id, tvdb_id, series_imdb_id, series_tmdb_id, series_tvdb_id,
			season_number, episode_number, started_at, last_progress, duration_seconds, last_action
		)
		SELECT $1, c.id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, 'party_start_pending'
		FROM watch_provider_connections c
		WHERE c.user_id=$16 AND c.profile_id=$17 AND c.provider=ANY($18::text[])
		  AND c.scrobble_enabled AND (c.rate_limited_until IS NULL OR c.rate_limited_until<=now())
		ON CONFLICT (playback_session_id, connection_id) DO NOTHING`,
		event.PlaybackSessionID, event.MediaItemID, event.ProviderItemKey, event.Kind,
		event.IMDbID, event.TMDBID, event.TVDBID, event.SeriesIMDbID, event.SeriesTMDBID, event.SeriesTVDBID,
		event.SeasonNumber, event.EpisodeNumber, event.OccurredAt, event.PositionSeconds, event.DurationSeconds,
		event.UserID, event.ProfileID, keys)
	return err
}

func (r *Registry) scrobbleKeys() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var keys []string
	for key, provider := range r.providers {
		if _, ok := provider.(Scrobbler); ok && provider.Capabilities().ScrobblePlayback {
			keys = append(keys, key)
		}
	}
	return keys
}

type partyStartClaim struct {
	ScrobbleSession
	ClaimedAt         time.Time
	SelectionRevision int64
}

// The attempt no longer carries the preparation revision after promotion.
// Match its unique transition to the room, then pin the revision for this
// dispatch. Both queries use p as the pending scrobble row.
const partyStartSelectionSQL = `
	SELECT r.selection_revision FROM playback_v3_attempts a
	JOIN watch_together_rooms r ON r.id=a.normalized_request #>> '{watch_party_preparation,room_id}'
	JOIN watch_provider_connections c ON c.id=p.connection_id
	CROSS JOIN LATERAL (
		SELECT r.runtime->'members'->(a.user_id::text || ':' || a.profile_id) AS member
	) m
	WHERE a.session_id=p.playback_session_id::uuid AND a.stopped_at IS NULL AND a.expires_at>now()
	  AND c.user_id=a.user_id AND c.profile_id=a.profile_id
	  AND r.phase='playing' AND r.selected_file_id=a.effective_media_file_id
	  AND r.runtime->>'selection_revision'=r.selection_revision::text
	  AND r.runtime->>'released_transition'=a.normalized_request #>> '{watch_party_preparation,transition_id}'
	  AND m.member->>'connected'='true' AND (m.member->>'lease_until')::timestamptz>now()
	  AND m.member->>'session_id'=p.playback_session_id`

// A process can die with work already in its in-memory ordering queue.
// Reclaim only after the dispatch deadline. The provider's event ID is
// derived from the operation and session, so a retry keeps its identity.
func (r *PostgresRepository) claimPartyStarts(ctx context.Context, sessionID string) ([]partyStartClaim, error) {
	rows, err := r.pool.Query(ctx, `
		WITH pending AS (
			SELECT playback_session_id,connection_id FROM watch_provider_scrobble_sessions
			WHERE last_action IN ('party_start_pending','party_start_sending') AND stop_sent_at IS NULL
			  AND ((last_action='party_start_pending' AND (last_error='' OR updated_at<now()-interval '10 seconds'))
			       OR updated_at < now()-$2::interval)
			  AND ($1::text='' OR playback_session_id=$1)
			ORDER BY updated_at,playback_session_id
			LIMIT 16 FOR UPDATE SKIP LOCKED
		), checked AS (
			-- A backup can restore the attempt and the scrobble, but never
			-- the room. Retire stale work before loading any credentials.
			SELECT p.*, (`+partyStartSelectionSQL+`) AS selection_revision FROM pending p
		), discarded AS (
			DELETE FROM watch_provider_scrobble_sessions s USING checked p
			WHERE p.selection_revision IS NULL AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		)
		UPDATE watch_provider_scrobble_sessions s
		SET last_action='party_start_sending',updated_at=clock_timestamp()
		FROM checked p WHERE p.selection_revision IS NOT NULL AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		RETURNING s.playback_session_id,s.connection_id::text,s.media_item_id,s.provider_item_key,s.kind,
			s.imdb_id,s.tmdb_id,s.tvdb_id,s.series_imdb_id,s.series_tmdb_id,s.series_tvdb_id,
			s.season_number,s.episode_number,s.started_at,s.last_progress,s.duration_seconds,s.updated_at AS claimed_at,p.selection_revision`, sessionID, confirmedStopLease)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByNameLax[partyStartClaim])
}

func (r *PostgresRepository) partyStartConnections(ctx context.Context, claims []partyStartClaim) (map[string]Connection, error) {
	ids := make([]string, 0, len(claims))
	for _, claim := range claims {
		ids = append(ids, claim.ConnectionID)
	}
	rows, err := r.pool.Query(ctx, `SELECT `+connectionColumns+` FROM watch_provider_connections
	WHERE id=ANY($1::uuid[]) AND scrobble_enabled AND (rate_limited_until IS NULL OR rate_limited_until<=now())`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]Connection, len(ids))
	for rows.Next() {
		conn, err := r.scanConnection(rows)
		if err != nil {
			return nil, err
		}
		out[conn.ID] = conn
	}
	return out, rows.Err()
}

// DispatchPartyStarts handles a just-committed start, or a bounded recovery
// batch on any API server when sessionID is empty.
func (s *Service) DispatchPartyStarts(ctx context.Context, sessionID string) error {
	repo, ok := s.repo.(*PostgresRepository)
	if !ok {
		return nil
	}
	claims, err := repo.claimPartyStarts(ctx, sessionID)
	if err != nil || len(claims) == 0 {
		return err
	}
	ids := make([]string, 0, len(claims))
	for _, claim := range claims {
		ids = append(ids, claim.MediaItemID)
	}
	connections, err := repo.partyStartConnections(ctx, claims)
	if err != nil {
		return err
	}
	titles := s.startMediaTitles(ctx, ids)
	results := make(chan error, len(claims))
	for _, claim := range claims {
		conn := connections[claim.ConnectionID]
		provider, _ := s.registry.Get(conn.Provider)
		scrobbler, ok := provider.(Scrobbler)
		if !ok || !provider.Capabilities().ScrobblePlayback || !conn.ScrobbleEnabled {
			results <- repo.discardPartyStart(ctx, claim)
			continue
		}
		event := scrobbleEventFromSession(claim.ScrobbleSession, conn, claim.StartedAt)
		s.enqueueOrderedScrobble(scrobbleDispatchKey(scrobbler, conn, event), func() {
			lookup, cancel := context.WithDeadline(ctx, claim.ClaimedAt.Add(ConfirmedStopDispatchTimeout))
			enriched := titledWithin(lookup, func() ScrobbleEvent { return scrobbleWithTitles(event, titles()) }, event)
			cancel()
			results <- s.deliverPartyStart(ctx, repo, claim, provider, scrobbler, conn, enriched)
		})
	}
	var joined error
	for range claims {
		select {
		case err := <-results:
			joined = errors.Join(joined, err)
		case <-ctx.Done():
			return errors.Join(joined, ctx.Err())
		}
	}
	return joined
}

func (s *Service) deliverPartyStart(parent context.Context, repo *PostgresRepository, claim partyStartClaim, provider Provider, scrobbler Scrobbler, conn Connection, event ScrobbleEvent) error {
	// The lease starts when the row is claimed, including time spent behind
	// an earlier event in the same connection's ordered queue.
	ctx, cancel := context.WithDeadline(parent, claim.ClaimedAt.Add(ConfirmedStopDispatchTimeout))
	defer cancel()
	cfg, err := s.serverConfig(ctx, conn.Provider)
	if err == nil {
		conn, err = s.refreshConnectionIfNeeded(ctx, provider, cfg, conn)
	}
	if err != nil {
		return errors.Join(err, repo.retryPartyStart(ctx, claim, "watch sync setup failed"))
	}
	submission := &partyStartSubmission{repo: repo, claim: claim}
	if plugin, ok := scrobbler.(*PluginProvider); ok {
		// Resolve the client and credentials before taking any row locks.
		err = plugin.applyScrobble(ctx, conn, event, pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START, submission)
	} else {
		err = submission.submit(ctx, func(call context.Context) error {
			return scrobbler.Start(call, cfg, conn, event)
		})
	}
	// A provider may decline the media type before any RPC. There is no
	// session to close or retry when the provider cannot play this item.
	if errors.Is(err, errPartyStartSuperseded) || (!submission.replied && errors.As(err, &watchSyncProviderFaultError{})) {
		return repo.discardPartyStart(ctx, claim)
	}
	if err != nil {
		err, persistErr := s.handleScrobbleError(ctx, conn, err)
		if !submission.replied || isRetryableProviderError(err) {
			return errors.Join(err, persistErr, repo.retryPartyStart(ctx, claim, err.Error()))
		}
		return errors.Join(err, persistErr, repo.completePartyStart(ctx, claim, err.Error()))
	}
	return repo.completePartyStart(ctx, claim, "")
}

var errPartyStartSuperseded = errors.New("party start superseded")

type partyStartSubmission struct {
	repo    *PostgresRepository
	claim   partyStartClaim
	replied bool
}

// submit runs only the provider RPC under the locks. Other Watch Sync
// operations pass nil and use their usual context and call path.
func (s *partyStartSubmission) submit(parent context.Context, send func(context.Context) error) error {
	if s == nil {
		return send(parent)
	}
	ctx, cancel := context.WithTimeout(parent, 1500*time.Millisecond)
	defer cancel()
	sessions := s.repo.partyStartLock.sessionLimit(s.repo.pool)
	select {
	case sessions <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	// A provider ignoring cancellation must not keep a transaction alive.
	// Keep its admission slot until both the call and the session have ended.
	var released chan struct{}
	defer func() {
		if released == nil {
			<-sessions
		} else {
			close(released)
		}
	}()

	session, err := pgx.ConnectConfig(ctx, s.repo.pool.Config().ConnConfig)
	if err != nil {
		return retryableProviderError{message: "could not open party start lock session"}
	}
	defer func() {
		closeCtx, stop := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer stop()
		_ = session.Close(closeCtx)
	}()
	if err := s.lockCurrent(ctx, session); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errPartyStartSuperseded
		}
		return retryableProviderError{message: "could not check the party start claim"}
	}
	released = make(chan struct{})
	result := make(chan error, 1)
	go func() {
		err := ctx.Err()
		if err == nil {
			err = send(ctx)
		}
		result <- err
		<-released
		<-sessions
	}()
	select {
	case err := <-result:
		s.replied = ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A confirmed stop writes p and changing the selection writes r. Wait for
// earlier writers and recheck the exact claim and selection under both
// locks. Closing the dedicated session rolls back this read-only work.
func (s *partyStartSubmission) lockCurrent(ctx context.Context, session *pgx.Conn) error {
	if _, err := session.Exec(ctx, "BEGIN; SET LOCAL statement_timeout='1500ms'; SET LOCAL idle_in_transaction_session_timeout='2s'"); err != nil {
		return err
	}
	claim := s.claim
	var current bool
	return session.QueryRow(ctx, `SELECT true FROM watch_provider_scrobble_sessions p
		WHERE p.playback_session_id=$1 AND p.connection_id=$2 AND p.updated_at=$3
		  AND p.last_action='party_start_sending' AND p.stop_sent_at IS NULL
		  AND (`+partyStartSelectionSQL+` FOR SHARE OF r)=$4
		FOR UPDATE OF p`, claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt, claim.SelectionRevision).Scan(&current)
}

// Setup, lock acquisition or delivery failed. Release just this lease and
// let the next sweep retry the same event after a short delay.
func (r *PostgresRepository) retryPartyStart(ctx context.Context, claim partyStartClaim, message string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, err := r.pool.Exec(cleanup, `UPDATE watch_provider_scrobble_sessions
	SET last_action='party_start_pending',last_error=$4,updated_at=clock_timestamp()
	WHERE playback_session_id=$1 AND connection_id=$2 AND updated_at=$3
	  AND last_action='party_start_sending' AND stop_sent_at IS NULL`,
		claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt, message)
	return err
}

func (r *PostgresRepository) discardPartyStart(ctx context.Context, claim partyStartClaim) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM watch_provider_scrobble_sessions
	WHERE playback_session_id=$1 AND connection_id=$2 AND updated_at=$3 AND last_action='party_start_sending'`,
		claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt)
	return err
}

func (r *PostgresRepository) completePartyStart(ctx context.Context, claim partyStartClaim, message string) error {
	_, err := r.pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions
	SET last_action='start', last_error=$4, updated_at=now()
	WHERE playback_session_id=$1 AND connection_id=$2 AND updated_at=$3 AND last_action='party_start_sending'`,
		claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt, message)
	return err
}
