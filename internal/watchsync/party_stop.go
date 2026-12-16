package watchsync

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// A superseded claim may have reached the provider on an earlier attempt.
// Keep the exact destination and event until its stop is confirmed. A fresh
// start rejected before submission has no provider session to close.
func (r *PostgresRepository) retirePartyStart(ctx context.Context, claim partyStartClaim) error {
	_, err := r.pool.Exec(ctx, `
		WITH current AS (
			SELECT p.playback_session_id,p.connection_id,p.last_action='party_stop_pending' AS stopped,
				c.provider_account_id<>'' AND c.provider_account_id IS NOT DISTINCT FROM p.party_provider_account_id AS matches
			FROM watch_provider_scrobble_sessions p JOIN watch_provider_connections c ON c.id=p.connection_id
			WHERE p.playback_session_id=$1 AND p.connection_id=$2 AND p.updated_at=$3
			  AND (p.last_action='party_start_sending' OR (p.last_action='party_stop_pending' AND p.party_start_uncertain))
			  AND p.stop_sent_at IS NULL
			FOR UPDATE OF p
		), discarded AS (
			DELETE FROM watch_provider_scrobble_sessions s USING current p
			WHERE p.matches AND NOT $4 AND NOT p.stopped AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		)
		UPDATE watch_provider_scrobble_sessions s
		SET last_action=CASE WHEN p.matches THEN 'party_stop_pending' ELSE 'party_stop_abandoned' END,
		    last_error='',party_start_uncertain=false,updated_at=clock_timestamp()
		FROM current p WHERE (NOT p.matches OR $4 OR p.stopped) AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id`,
		claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt, claim.Uncertain)
	return err
}

// Recovery belongs to one original provider account, even when other
// connections on the profile have since been added or replaced. Normal
// confirmed stops and these workers share the same lease and receipt.
func (r *PostgresRepository) claimPartyStops(ctx context.Context, sessionID string) ([]partyStartClaim, error) {
	rows, err := r.pool.Query(ctx, `
		WITH pending AS (
			SELECT p.playback_session_id,p.connection_id,
				c.provider_account_id<>'' AND
				c.provider_account_id IS NOT DISTINCT FROM p.party_provider_account_id AS eligible
			FROM watch_provider_scrobble_sessions p JOIN watch_provider_connections c ON c.id=p.connection_id
			WHERE p.last_action IN ('party_stop_pending','party_stop_sending') AND p.stop_sent_at IS NULL
			  AND ((p.last_action='party_stop_pending' AND NOT p.party_start_uncertain AND (p.last_error='' OR p.updated_at<now()-interval '10 seconds'))
			       OR p.updated_at < now()-$2::interval)
			  AND ((c.scrobble_enabled AND (c.rate_limited_until IS NULL OR c.rate_limited_until<=now()))
			       OR c.provider_account_id='' OR c.provider_account_id IS DISTINCT FROM p.party_provider_account_id)
			  AND ($1::text='' OR p.playback_session_id=$1)
			ORDER BY p.updated_at,p.playback_session_id
			LIMIT 16 FOR UPDATE OF p SKIP LOCKED
		), abandoned AS (
			-- Keep the old binding so a later confirmed stop cannot insert
			-- a new event addressed to the replacement account.
			UPDATE watch_provider_scrobble_sessions s
			SET last_action='party_stop_abandoned',updated_at=clock_timestamp()
			FROM pending p WHERE NOT p.eligible AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		)
		UPDATE watch_provider_scrobble_sessions s
		SET last_action='party_stop_sending',party_start_uncertain=false,updated_at=clock_timestamp()
		FROM pending p WHERE p.eligible AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		RETURNING s.playback_session_id,s.connection_id::text,s.media_item_id,s.provider_item_key,s.kind,
			s.imdb_id,s.tmdb_id,s.tvdb_id,s.series_imdb_id,s.series_tmdb_id,s.series_tvdb_id,
			s.season_number,s.episode_number,s.started_at,s.last_progress,s.duration_seconds,s.history_id,s.completed,s.updated_at AS claimed_at,
			s.party_provider_account_id AS provider_account_id`, sessionID, confirmedStopLease)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByNameLax[partyStartClaim])
}

func (s *Service) recoverPartyStops(ctx context.Context, repo partyScrobbleStore, sessionID string) error {
	claims, err := repo.claimPartyStops(ctx, sessionID)
	if err != nil || len(claims) == 0 {
		return err
	}
	ids := make([]string, len(claims))
	media := make([]string, len(claims))
	for i, claim := range claims {
		ids[i], media[i] = claim.ConnectionID, claim.MediaItemID
	}
	connections, err := repo.partyStartConnections(ctx, ids)
	if err != nil {
		return err
	}
	titles := s.startMediaTitles(ctx, media)
	results := make(chan error, len(claims))
	for _, claim := range claims {
		conn := connections[claim.ConnectionID]
		provider, _ := s.registry.Get(conn.Provider)
		scrobbler, ok := provider.(Scrobbler)
		if !ok || !provider.Capabilities().ScrobblePlayback || !conn.ScrobbleEnabled || conn.ProviderAccountID != claim.ProviderAccountID {
			results <- repo.retryPartyStop(ctx, claim)
			continue
		}
		event := scrobbleEventFromSession(claim.ScrobbleSession, conn, s.now())
		s.enqueueOrderedScrobble(scrobbleDispatchKey(scrobbler, conn, event), func() {
			call, cancel := context.WithDeadline(context.WithoutCancel(ctx), claim.ClaimedAt.Add(ConfirmedStopDispatchTimeout))
			defer cancel()
			enriched := titledWithin(call, func() ScrobbleEvent { return scrobbleWithTitles(event, titles()) }, event)
			results <- s.deliverPartyStop(call, repo, claim, provider, scrobbler, conn, enriched)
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

func (s *Service) deliverPartyStop(ctx context.Context, repo partyScrobbleStore, claim partyStartClaim, provider Provider, scrobbler Scrobbler, conn Connection, event ScrobbleEvent) error {
	cfg, err := s.serverConfig(ctx, conn.Provider)
	if err == nil {
		conn, err = s.refreshConnectionIfNeeded(ctx, provider, cfg, conn)
	}
	if err != nil || conn.ProviderAccountID != claim.ProviderAccountID {
		return errors.Join(err, repo.retryPartyStop(ctx, claim))
	}
	// Setup and the ordered queue may outlive the caller, a rebind or a
	// terminal playback event. Recheck ownership before using credentials.
	current, err := repo.partyStopCurrent(ctx, claim)
	if err != nil || !current {
		return errors.Join(err, repo.retryPartyStop(ctx, claim))
	}
	return s.dispatchScrobble(ctx, scrobbler, cfg, conn, event, scrobbleActionStop, &claim.ClaimedAt)
}

func (r *PostgresRepository) partyStopCurrent(ctx context.Context, claim partyStartClaim) (bool, error) {
	var current bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM watch_provider_scrobble_sessions p JOIN watch_provider_connections c ON c.id=p.connection_id
		WHERE p.playback_session_id=$1 AND p.connection_id=$2 AND p.updated_at=$3
		  AND p.last_action='party_stop_sending' AND p.stop_sent_at IS NULL
		  AND c.provider_account_id=p.party_provider_account_id AND c.provider_account_id=$4
		  AND c.scrobble_enabled AND (c.rate_limited_until IS NULL OR c.rate_limited_until<=now())
	)`, claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt, claim.ProviderAccountID).Scan(&current)
	return current, err
}

func (r *PostgresRepository) retryPartyStop(ctx context.Context, claim partyStartClaim) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return r.FailConfirmedScrobbleStop(cleanup, claim.PlaybackSessionID, claim.ConnectionID,
		claim.LastProgress, claim.HistoryID, claim.ClaimedAt, "watch sync stop setup unavailable")
}

// Preserve the terminal position if a different worker still owns Start.
// The original timestamp is its lease token. A reply releases the Stop for
// delivery immediately, and a lost worker leaves it eligible after expiry.
func (r *PostgresRepository) queueStopBehindPartyStart(ctx context.Context, event ScrobbleEvent, confirm bool) error {
	_, err := r.pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions p
	SET last_action='party_stop_pending', party_start_uncertain=true, last_error='',
	    last_progress=$2, history_id=COALESCE(NULLIF($3,''),p.history_id),
	    duration_seconds=$4, completed=$5
	FROM watch_provider_connections c
	WHERE p.playback_session_id=$1 AND p.connection_id=c.id AND p.stop_sent_at IS NULL
	  AND (p.last_action='party_start_sending' OR (p.party_start_uncertain AND
	       (p.last_action='party_start_pending' OR ($8 AND p.last_action='party_stop_pending'))))
	  AND c.user_id=$6 AND c.profile_id=$7 AND c.provider_account_id=p.party_provider_account_id`,
		event.PlaybackSessionID, event.PositionSeconds, event.HistoryID, event.DurationSeconds, event.Completed,
		event.UserID, event.ProfileID, confirm)
	return err
}
