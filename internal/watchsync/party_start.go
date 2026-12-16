package watchsync

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// QueuePartyStart records one submission per enabled connection before the
// first frame commits. Rate limits defer dispatch. Never refresh credentials
// or call the provider in the playback transaction.
func (s *Service) QueuePartyStart(ctx context.Context, tx pgx.Tx, event ScrobbleEvent) error {
	keys := s.registry.scrobbleKeys()
	if len(keys) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO watch_provider_scrobble_sessions (
			playback_session_id, connection_id, media_item_id, provider_item_key, kind,
			imdb_id, tmdb_id, tvdb_id, series_imdb_id, series_tmdb_id, series_tvdb_id,
			season_number, episode_number, started_at, last_progress, duration_seconds, last_action, party_provider_account_id
		)
		SELECT $1, c.id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, 'party_start_pending', c.provider_account_id
		FROM watch_provider_connections c
		WHERE c.user_id=$16 AND c.profile_id=$17 AND c.provider=ANY($18::text[])
		  AND c.provider_account_id<>'' AND c.scrobble_enabled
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

type partyScrobbleStore interface {
	claimPartyStarts(context.Context, string) ([]partyStartClaim, error)
	claimPartyStops(context.Context, string) ([]partyStartClaim, error)
	partyStartConnections(context.Context, []string) (map[string]Connection, error)
	newPartyStartSubmission(partyStartClaim) *partyStartSubmission
	retirePartyStart(context.Context, partyStartClaim) error
	retryPartyStart(context.Context, partyStartClaim, string) error
	completePartyStart(context.Context, partyStartClaim, string) error
	queueStopBehindPartyStart(context.Context, ScrobbleEvent, bool) error
	partyStopCurrent(context.Context, partyStartClaim) (bool, error)
	retryPartyStop(context.Context, partyStartClaim) error
	canDispatchScrobble(context.Context, string, Connection) (bool, error)
}

func (r *PostgresRepository) partyStore() partyScrobbleStore { return r }

func (r *PostgresRepository) newPartyStartSubmission(claim partyStartClaim) *partyStartSubmission {
	return &partyStartSubmission{repo: r, claim: claim}
}

type partyStartClaim struct {
	ScrobbleSession
	ClaimedAt         time.Time
	SelectionRevision int64
	ProviderAccountID string
	Uncertain         bool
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
	  AND c.provider_account_id=p.party_provider_account_id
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
		WITH checked AS (
			SELECT p.playback_session_id,p.connection_id,p.party_provider_account_id,
				p.party_start_uncertain OR p.last_action='party_start_sending' AS uncertain,
				c.provider_account_id IS NOT DISTINCT FROM p.party_provider_account_id AS bound,
				current_room.selection_revision
			FROM watch_provider_scrobble_sessions p
			JOIN watch_provider_connections c ON c.id=p.connection_id
			LEFT JOIN LATERAL (`+partyStartSelectionSQL+`) current_room ON true
			WHERE p.last_action IN ('party_start_pending','party_start_sending') AND p.stop_sent_at IS NULL
			  AND ((p.last_action='party_start_pending' AND NOT p.party_start_uncertain AND (p.last_error='' OR p.updated_at<now()-interval '10 seconds'))
			       OR p.updated_at < now()-$2::interval)
			  AND ($1::text='' OR p.playback_session_id=$1)
			  -- A disabled or throttled account must not take a batch slot
			  -- while its selection is still live.
			  AND (current_room.selection_revision IS NULL OR
			       (c.scrobble_enabled AND (c.rate_limited_until IS NULL OR c.rate_limited_until<=now())))
			ORDER BY p.updated_at,p.playback_session_id
			LIMIT 16 FOR UPDATE OF p SKIP LOCKED
		), discarded AS (
			DELETE FROM watch_provider_scrobble_sessions s USING checked p
			WHERE p.selection_revision IS NULL AND p.bound AND NOT p.uncertain
			  AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		), retired AS (
			-- A dead worker could have sent Start before it lost the reply.
			-- Never send a compensating Stop to a different account.
			UPDATE watch_provider_scrobble_sessions s
			SET last_action=CASE WHEN p.bound THEN 'party_stop_pending' ELSE 'party_stop_abandoned' END,
			    last_error='',party_start_uncertain=false,updated_at=clock_timestamp()
			FROM checked p WHERE p.selection_revision IS NULL AND (p.uncertain OR NOT p.bound)
			  AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		)
		UPDATE watch_provider_scrobble_sessions s
		SET last_action='party_start_sending',party_start_uncertain=p.uncertain,updated_at=clock_timestamp()
		FROM checked p WHERE p.selection_revision IS NOT NULL AND s.playback_session_id=p.playback_session_id AND s.connection_id=p.connection_id
		RETURNING s.playback_session_id,s.connection_id::text,s.media_item_id,s.provider_item_key,s.kind,
			s.imdb_id,s.tmdb_id,s.tvdb_id,s.series_imdb_id,s.series_tmdb_id,s.series_tvdb_id,
			s.season_number,s.episode_number,s.started_at,s.last_progress,s.duration_seconds,s.updated_at AS claimed_at,
			p.selection_revision,p.uncertain,p.party_provider_account_id AS provider_account_id`, sessionID, confirmedStopLease)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByNameLax[partyStartClaim])
}

// A connection with unreadable stored credentials is unavailable to this
// batch. Its own claim backs off while the other accounts continue.
func (r *PostgresRepository) partyStartConnections(ctx context.Context, ids []string) (map[string]Connection, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+connectionColumns+` FROM watch_provider_connections
	WHERE id=ANY($1::uuid[]) AND scrobble_enabled AND (rate_limited_until IS NULL OR rate_limited_until<=now())`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]Connection, len(ids))
	for rows.Next() {
		conn, err := r.scanConnection(rows)
		if err == nil {
			out[conn.ID] = conn
		}
	}
	return out, rows.Err()
}

// DispatchPartyStarts handles a just-committed start, or a bounded recovery
// batch on any API server when sessionID is empty.
func (s *Service) DispatchPartyStarts(ctx context.Context, sessionID string) error {
	repo := s.repo.partyStore()
	if repo == nil {
		return nil
	}
	claims, err := repo.claimPartyStarts(ctx, sessionID)
	if err != nil {
		return err
	}
	// Claiming a stale start can leave a stop for this same sweep. Dispatch
	// independently so a slow Stop cannot consume another Start's lease.
	if len(claims) == 0 {
		return s.recoverPartyStops(ctx, repo, sessionID)
	}
	stops := make(chan error, 1)
	go func() { stops <- s.recoverPartyStops(ctx, repo, sessionID) }()
	startErr := s.dispatchClaimedPartyStarts(ctx, repo, claims)
	select {
	case stopErr := <-stops:
		return errors.Join(startErr, stopErr)
	case <-ctx.Done():
		return errors.Join(startErr, ctx.Err())
	}
}

func (s *Service) dispatchClaimedPartyStarts(ctx context.Context, repo partyScrobbleStore, claims []partyStartClaim) error {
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
		conn, available := connections[claim.ConnectionID]
		if !available {
			results <- repo.retryPartyStart(ctx, claim, "watch sync connection unavailable")
			continue
		}
		provider, _ := s.registry.Get(conn.Provider)
		scrobbler, ok := provider.(Scrobbler)
		if !ok || !provider.Capabilities().ScrobblePlayback || conn.ProviderAccountID != claim.ProviderAccountID {
			results <- repo.retirePartyStart(ctx, claim)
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

func (s *Service) deliverPartyStart(parent context.Context, repo partyScrobbleStore, claim partyStartClaim, provider Provider, scrobbler Scrobbler, conn Connection, event ScrobbleEvent) error {
	// The lease starts when the row is claimed, including time spent behind
	// an earlier event in the same connection's ordered queue.
	if err := parent.Err(); err != nil {
		return errors.Join(err, repo.retryPartyStart(parent, claim, "dispatch canceled before setup"))
	}
	// A short reconciliation cycle can end while the RPC is in flight.
	// The persisted claim, not the sweep, bounds that provider request.
	ctx, cancel := context.WithDeadline(context.WithoutCancel(parent), claim.ClaimedAt.Add(ConfirmedStopDispatchTimeout))
	defer cancel()
	cfg, err := s.serverConfig(ctx, conn.Provider)
	if err == nil {
		conn, err = s.refreshConnectionIfNeeded(ctx, provider, cfg, conn)
	}
	if err != nil {
		return errors.Join(err, repo.retryPartyStart(ctx, claim, "watch sync setup failed"))
	}
	if conn.ProviderAccountID != claim.ProviderAccountID {
		return repo.retirePartyStart(ctx, claim)
	}
	submission := repo.newPartyStartSubmission(claim)
	if plugin, ok := scrobbler.(*PluginProvider); ok {
		// Resolve the client and credentials before taking any row locks.
		err = plugin.applyScrobble(ctx, conn, event, pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START, submission)
	} else {
		err = submission.submit(ctx, func(call context.Context) error {
			return scrobbler.Start(call, cfg, conn, event)
		})
	}
	if errors.Is(err, errPartyStartDeferred) {
		return repo.retryPartyStart(ctx, claim, "")
	}
	// A provider may decline the media type before any RPC. There is no
	// session to close or retry when the provider cannot play this item.
	if errors.Is(err, errPartyStartSuperseded) || (!submission.replied && errors.As(err, &watchSyncProviderFaultError{})) {
		return repo.retirePartyStart(ctx, claim)
	}
	if err != nil {
		err, persistErr := s.handleScrobbleError(ctx, conn, err)
		_, limited := AsRateLimited(err)
		if !submission.replied || limited || isRetryableProviderError(err) {
			claim.Uncertain = claim.Uncertain || (submission.attempted && !submission.replied)
			return errors.Join(err, persistErr, repo.retryPartyStart(ctx, claim, err.Error()))
		}
		return errors.Join(err, persistErr, repo.completePartyStart(ctx, claim, err.Error()))
	}
	return repo.completePartyStart(ctx, claim, "")
}

var (
	errPartyStartSuperseded = errors.New("party start superseded")
	errPartyStartDeferred   = errors.New("party start deferred")
)

type partyStartSubmission struct {
	repo      *PostgresRepository
	claim     partyStartClaim
	attempted bool
	replied   bool
}

// Release the room and connection locks promptly even if the plugin needs
// longer. The durable Start lease orders Stop delivery once the locks end.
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
	// Retain admission until the call and its lock session both finish,
	// even if a misbehaving provider ignores its own deadline.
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
	releaseLocks := sync.OnceFunc(func() {
		closeCtx, stop := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer stop()
		_ = session.Close(closeCtx)
	})
	defer releaseLocks()
	if err := s.lockCurrent(ctx, session); err != nil {
		if errors.Is(err, errPartyStartDeferred) {
			return err
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return errPartyStartSuperseded
		}
		return retryableProviderError{message: "could not check the party start claim"}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.attempted = true
	released = make(chan struct{})
	result := make(chan error, 1)
	go func() {
		err := ctx.Err()
		if err == nil {
			err = send(parent)
		}
		result <- err
		<-released
		<-sessions
	}()
	// Only the lock window is short. Some plugins reserve up to 30 seconds
	// of the RPC deadline before they can issue an upstream request.
	stop := context.AfterFunc(ctx, releaseLocks)
	defer stop()
	select {
	case err := <-result:
		s.replied = parent.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
		return err
	case <-parent.Done():
		return parent.Err()
	}
}

// Serialize submission against confirmed stops (p), room changes (r)
// and account or preference changes (c). A temporary opt-out holds the
// claim, whereas a different provider account invalidates it permanently.
func (s *partyStartSubmission) lockCurrent(ctx context.Context, session *pgx.Conn) error {
	if _, err := session.Exec(ctx, "BEGIN; SET LOCAL statement_timeout='1500ms'; SET LOCAL idle_in_transaction_session_timeout='2s'"); err != nil {
		return err
	}
	claim := s.claim
	var enabled bool
	err := session.QueryRow(ctx, `
		SELECT c.scrobble_enabled AND (c.rate_limited_until IS NULL OR c.rate_limited_until<=now())
		FROM watch_provider_scrobble_sessions p
		JOIN watch_provider_connections c ON c.id=p.connection_id
		WHERE p.playback_session_id=$1 AND p.connection_id=$2 AND p.updated_at=$3
		  AND p.last_action='party_start_sending' AND p.stop_sent_at IS NULL
		  AND c.provider_account_id=p.party_provider_account_id AND c.provider_account_id=$5
		  AND (`+partyStartSelectionSQL+` FOR SHARE OF r)=$4
		FOR UPDATE OF p FOR SHARE OF c`, claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt,
		claim.SelectionRevision, claim.ProviderAccountID).Scan(&enabled)
	if err == nil && !enabled {
		return errPartyStartDeferred
	}
	return err
}

func (r *PostgresRepository) retryPartyStart(ctx context.Context, claim partyStartClaim, message string) error {
	return r.finishPartyStart(ctx, claim, "party_start_pending", message, claim.Uncertain)
}

func (r *PostgresRepository) completePartyStart(ctx context.Context, claim partyStartClaim, message string) error {
	return r.finishPartyStart(ctx, claim, "start", message, false)
}

// A terminal event can replace the requested action while preserving the
// Start lease. Its payload wins. A lost reply keeps the Stop deferred until
// the lease expires, just as it would after the submitting worker died.
func (r *PostgresRepository) finishPartyStart(ctx context.Context, claim partyStartClaim, action, message string, uncertain bool) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, err := r.pool.Exec(cleanup, `UPDATE watch_provider_scrobble_sessions
	SET last_action=CASE WHEN last_action='party_stop_pending' THEN last_action ELSE $4 END,
	    last_error=$5,party_start_uncertain=$6,
	    updated_at=CASE WHEN $6 THEN updated_at ELSE clock_timestamp() END
	WHERE playback_session_id=$1 AND connection_id=$2 AND updated_at=$3 AND stop_sent_at IS NULL
	  AND (last_action='party_start_sending' OR (last_action='party_stop_pending' AND party_start_uncertain))`,
		claim.PlaybackSessionID, claim.ConnectionID, claim.ClaimedAt, action, message, uncertain)
	return err
}
