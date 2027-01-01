package remote

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback"
)

type attemptKey struct{}
type launch struct {
	id, login string
	pinned    bool
}

// WithAttempt lets the selected device redeem its own reservation via the
// normal v3 planner. No credential or reservation URL passes between devices.
func WithAttempt(ctx context.Context, req playback.StartRequestV3, login string) context.Context {
	return context.WithValue(ctx, attemptKey{}, launch{req.PlaybackAttemptID, login, !req.AllowsAlternateVersions() && req.StartPosition != nil && req.ProgressPersistence != playback.ProgressPersistenceClientV3 && req.WatchPartyPreparation == nil})
}

// Take the account lock only for the short capacity decision, never for a
// client round trip, an encoder launch or a policy lookup.
func lockAccount(ctx context.Context, tx pgx.Tx, user int) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1380273487,$1::int)`, user)
	return err
}

// Count a session once even while it has a startup lease, a plan and a
// lifecycle row. A move holds the precise source slot across the stop.
func used(ctx context.Context, tx pgx.Tx, user int, excludeSessions []string, excludeSlot string) (int, int, error) {
	var streams, encoders int
	err := tx.QueryRow(ctx, `
	WITH occupied AS (
	  SELECT coalesce(c.session_id,c.source_session_id,c.slot_id) id,c.transcode encoder,
	     l.session_id IS NULL OR coalesce(l.activity_at,l.started_at)>now()-$8::interval AS stream
	  FROM playback_remote_capacity c
	  LEFT JOIN playback_v3_attempts a ON a.session_id=c.session_id
	  LEFT JOIN playback_session_lifecycle l ON l.session_id=c.session_id
	  WHERE c.user_id=$1 AND c.expires_at>now() AND c.slot_id IS DISTINCT FROM NULLIF($3,'')::uuid
	  AND a.stopped_at IS NULL AND l.state IS DISTINCT FROM 'stopped'
	  UNION ALL
	  SELECT l.session_id,coalesce(a.frozen_recipe->>'play_method',l.start_facts->>'play_method')='transcode',
	     -- Heartbeats keep the encoder alive. Only progress keeps the
	     -- stream slot after NoProgressSlotGrace, even when paused.
	     coalesce(l.activity_at,l.started_at)>now()-$8::interval
	     AND (l.state<>'paused' OR greatest(l.activity_at,l.updated_at,a.updated_at)>now()-$4::interval)
	  FROM playback_session_lifecycle l LEFT JOIN playback_v3_attempts a ON a.session_id=l.session_id
	  WHERE l.user_id=$1 AND l.state<>'stopped' AND a.stopped_at IS NULL
	  AND (l.started_at>now()-$5::interval
	       OR greatest(l.activity_at,l.updated_at,a.updated_at)>now()-
	          CASE WHEN l.state='paused' THEN $7::interval ELSE $6::interval END
	       OR EXISTS(SELECT FROM playback_sessions_sync s WHERE s.session_id=l.session_id::text
	                 AND s.last_sync_at>now()-$6::interval))
	  UNION ALL
	  SELECT a.session_id,a.frozen_recipe->>'play_method'='transcode',true
	  FROM playback_v3_attempts a
	  WHERE a.user_id=$1 AND a.session_id IS NOT NULL AND a.stopped_at IS NULL AND a.expires_at>now()
	  AND a.updated_at>now()-$5::interval
	  AND NOT EXISTS(SELECT FROM playback_session_lifecycle l WHERE l.session_id=a.session_id)
	), slots AS (
	  SELECT id,bool_or(encoder) encoder,bool_or(stream) stream FROM occupied
	  WHERE id::text<>ALL($2::text[]) GROUP BY id
	)
	SELECT count(*) FILTER(WHERE stream),count(*) FILTER(WHERE encoder) FROM slots`,
		user, excludeSessions, excludeSlot, playback.PausedStreamSlotGrace, playback.StartupSessionGrace,
		playback.DefaultActiveSessionGrace, playback.DefaultPausedSessionGrace, playback.NoProgressSlotGrace).Scan(&streams, &encoders)
	return streams, encoders, err
}

func (s *Service) admit(ctx context.Context, session playback.Session, limits playback.SessionLimits, reconstruct bool) (playback.SharedClaim, error) {
	intent, _ := ctx.Value(attemptKey{}).(launch)
	var version string
	var upgraded bool
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, session.UserID); err != nil {
			return err
		}
		var slot string
		if intent.id != "" && !reconstruct {
			var allowed bool
			err := tx.QueryRow(ctx, `SELECT slot_id::text,user_id=$2 AND profile_id=$3 AND login_id=$4 AND file_id=$5 AND expires_at>clock_timestamp() AND session_id IS NULL
				FROM playback_remote_capacity WHERE attempt_id=$1 FOR UPDATE`, intent.id, session.UserID, session.ProfileID, intent.login, session.MediaFileID).Scan(&slot, &allowed)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if slot != "" && (!allowed || !intent.pinned) {
				return playback.ErrPlaybackNotAllowed
			}
		}
		transcode := session.PlayMethod == playback.PlayTranscode
		if limits.MaxStreams > 0 || limits.MaxTranscodes > 0 && transcode {
			exclude := []string{session.ID, playback.ReplacedSession(ctx)}
			streams, encoders, err := used(ctx, tx, session.UserID, exclude, slot)
			if err != nil {
				return err
			}
			if limits.MaxStreams > 0 && streams >= limits.MaxStreams {
				return playback.ErrTooManyStreams
			}
			if transcode && limits.MaxTranscodes > 0 && encoders >= limits.MaxTranscodes {
				return playback.ErrTooManyTranscodes
			}
		}
		if slot != "" {
			return tx.QueryRow(ctx, `UPDATE playback_remote_capacity SET session_id=$2,transcode=$3,expires_at=now()+$4::interval WHERE slot_id=$1
				RETURNING xmin::text`, slot, session.ID, transcode, playback.StartupSessionGrace).Scan(&version)
		}
		if limits.MaxStreams <= 0 && limits.MaxTranscodes <= 0 {
			return nil
		}
		if reconstruct {
			// Recovery sees the last published method. Rewriting an active
			// reservation during a replan would drop its provisional encoder
			// or invalidate the owner's rollback even if the flag stayed set.
			var encoder bool
			err := tx.QueryRow(ctx, `SELECT transcode FROM playback_remote_capacity
				WHERE session_id=$1 AND expires_at>now() FOR UPDATE`, session.ID).Scan(&encoder)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil && (encoder || !transcode) {
				return nil
			}
			upgraded = err == nil
		}
		return tx.QueryRow(ctx, `INSERT INTO playback_remote_capacity(user_id,profile_id,slot_id,session_id,transcode,expires_at)
			VALUES($1,$2,$3,$3,$4,now()+$5::interval)
			ON CONFLICT(session_id) DO UPDATE SET transcode=excluded.transcode,expires_at=excluded.expires_at
			RETURNING xmin::text`, session.UserID, session.ProfileID, session.ID, transcode, playback.StartupSessionGrace).Scan(&version)
	})
	if err != nil || version == "" {
		return playback.SharedClaim{}, err
	}
	return s.capacityClaim(session.ID, version, upgraded), nil
}

// Only undo our transaction's row version. The original stream still
// owns its slot, and a later admission on another node may already have
// changed that same session's method again.
func (s *Service) capacityClaim(id, version string, upgraded bool) playback.SharedClaim {
	restore := func(original playback.PlayMethod) {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := s.db.Exec(rollbackCtx, `UPDATE playback_remote_capacity SET transcode=$3
			WHERE session_id=$1 AND xmin::text=$2`, id, version, original == playback.PlayTranscode); err != nil {
			slog.WarnContext(rollbackCtx, "Failed to restore playback capacity after replan", "error", err)
		}
	}
	release := func() {
		if upgraded {
			restore(playback.PlayDirect)
			return
		}
		s.releaseClaim(context.Background(), id, version)
	}
	return playback.SharedClaim{Release: release, Restore: restore}
}

func (s *Service) release(ctx context.Context, session *playback.Session) {
	s.releaseClaim(ctx, session.ID, "")
}

func (s *Service) releaseClaim(ctx context.Context, id, version string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	// Only a rollback before SaveAttempt returns the claim to the command.
	// A durable stop must stay bound to its session so used sees stopped_at
	// and a late start cannot redeem the same reservation all over again.
	_, err := s.db.Exec(ctx, `WITH released AS (
		DELETE FROM playback_remote_capacity WHERE session_id=$1 AND operation_id IS NULL
		 AND ($2='' OR xmin::text=$2)
	)
	UPDATE playback_remote_capacity c SET session_id=NULL,transcode=false
	WHERE c.session_id=$1 AND c.operation_id IS NOT NULL AND ($2='' OR c.xmin::text=$2) AND NOT EXISTS (
	    SELECT FROM playback_v3_attempts a WHERE a.session_id=$1
	)`, id, version)
	if err != nil {
		slog.WarnContext(ctx, "Failed to release playback reservation", "error", err)
	}
}

// A screen asked to give way for the next episode may still get there by
// itself. Its own start must not compete with a slot held for it.
func (op *operation) holdsSlot(cmd RemoteCommand) bool {
	if cmd.ChannelID != "" {
		return false // The screen's own start takes the stream and enforces the limit.
	}
	return cmd.PlaybackAttemptID != "" || cmd.Action == commandYield && op.Request.Action == actionMove
}

// Reserve the full set before publishing any start. A yield temporarily
// owns the original session's slot. Transfer that hold to the issued start
// or restore command in the same transaction that removes the old command.
func (r *room) reserve(ctx context.Context, tx pgx.Tx, a Actor) error {
	if err := lockAccount(ctx, tx, a.UserID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM playback_remote_capacity WHERE user_id=$1 AND expires_at<now()-interval '1 day'`, a.UserID); err != nil {
		return err
	}
	var ids []string
	for _, op := range r.Operations {
		for _, cmd := range op.Commands {
			if op.holdsSlot(cmd) {
				ids = append(ids, cmd.ID)
			}
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE playback_remote_capacity SET expires_at=now()
	WHERE user_id=$1 AND profile_id=$2 AND operation_id IS NOT NULL AND session_id IS NULL AND expires_at>now()
	AND NOT (slot_id=ANY(coalesce($3::text[],'{}')::uuid[]))`, a.UserID, a.ProfileID, ids); err != nil {
		return err
	}
	for _, op := range r.Operations {
		for id, cmd := range op.Commands {
			d := r.Devices[id]
			if d == nil || !op.holdsSlot(cmd) {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO playback_remote_capacity(user_id,profile_id,slot_id,operation_id,source_session_id,login_id,file_id,attempt_id,expires_at)
			 VALUES($1,$2,$3,$4,NULLIF($5,'')::uuid,$6,$7::text::bigint,NULLIF($8,''),$9)
			 ON CONFLICT(slot_id) DO NOTHING`, a.UserID, a.ProfileID, cmd.ID, cmd.OperationID, cmd.SessionID, d.Login, cmd.FileID, cmd.PlaybackAttemptID, time.UnixMilli(cmd.ExpiresAtMS)); err != nil {
				return err
			}
		}
	}
	return nil
}

// allowance is what an account may play at once and the live TV channels it
// already plays. used cannot see those: they are not playback sessions.
type allowance struct {
	playback.SessionLimits
	live int
}

// allowance is read before the transaction that takes the account lock. The
// live count needs a connection of its own.
func (s *Service) allowance(ctx context.Context, user int) (allowance, error) {
	if s.sessions == nil {
		return allowance{}, ErrForbidden
	}
	limits, err := s.sessions.LimitsForUser(ctx, user)
	if err != nil {
		return allowance{}, err
	}
	allowed := allowance{SessionLimits: limits}
	if limits.MaxStreams > 0 {
		allowed.live = s.sessions.OtherStreams(ctx, user)
	}
	return allowed, nil
}

// Check the selected set before inviting any device and each one again as it
// accepts. reserve runs under this same transaction and account lock.
func (op *operation) fits(ctx context.Context, tx pgx.Tx, user int, allowed allowance, screens int) (bool, error) {
	// The source of a channel stops first, and its live stream cannot be told
	// apart from the others. Counting it would keep a one-stream account from
	// ever moving a channel.
	if allowed.MaxStreams <= 0 || op.Request.Action == actionMove && op.Playback.ChannelID != "" {
		return true, nil
	}
	if err := lockAccount(ctx, tx, user); err != nil {
		return false, err
	}
	exclude := []string{}
	if op.Request.Action == actionMove {
		exclude = append(exclude, op.Request.SessionID)
	}
	streams, _, err := used(ctx, tx, user, exclude, "")
	return streams+allowed.live+screens <= allowed.MaxStreams, err
}

// checkCapacity ends the newest request if the account has no stream for the
// screens it asks for.
func (r *room) checkCapacity(ctx context.Context, tx pgx.Tx, a Actor, allowed allowance, now int64) error {
	op := r.Operations[len(r.Operations)-1]
	fits, err := op.fits(ctx, tx, a.UserID, allowed, len(op.Request.TargetIDs))
	if err == nil && !fits && op.State.Status == statusPending {
		op.finish(reasonStreamLimit, now)
	}
	return err
}

// A lost acknowledgement is not a failed start. Serialize with admission
// so either the attempt is still unclaimed and can be withdrawn, or the
// receiving player has to stop it before another screen may resume.
func canAbandon(ctx context.Context, tx pgx.Tx, a Actor, cmd RemoteCommand) error {
	claimed, err := claimedAttempts(ctx, tx, a, cmd.PlaybackAttemptID)
	if err == nil && len(claimed) > 0 {
		return ErrConflict
	}
	return err
}

// claimedAttempts returns the session of each attempt that took its stream
// and has not stopped.
func claimedAttempts(ctx context.Context, tx pgx.Tx, a Actor, attempts ...string) (map[string]string, error) {
	if err := lockAccount(ctx, tx, a.UserID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT c.attempt_id,c.session_id::text FROM playback_remote_capacity c
	LEFT JOIN playback_v3_attempts p ON p.playback_attempt_id=c.attempt_id
	WHERE c.attempt_id=ANY($1) AND c.user_id=$2 AND c.profile_id=$3
	AND c.session_id IS NOT NULL AND p.stopped_at IS NULL
	AND (p.playback_attempt_id IS NULL OR p.session_id IS NOT NULL)`, attempts, a.UserID, a.ProfileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	claimed := make(map[string]string)
	for rows.Next() {
		var attempt, session string
		if err := rows.Scan(&attempt, &session); err != nil {
			return nil, err
		}
		claimed[attempt] = session
	}
	return claimed, rows.Err()
}

// findAdmitted looks up which screens with an unanswered start already took
// their stream. The account lock keeps the others from taking it until this
// request has withdrawn their reservations.
func (r *room) findAdmitted(ctx context.Context, tx pgx.Tx, a Actor) error {
	screens := make(map[string]string)
	for _, op := range r.Operations {
		for id, cmd := range op.Commands {
			if cmd.PlaybackAttemptID != "" && cmd.ChannelID == "" {
				screens[cmd.PlaybackAttemptID] = id
			}
		}
	}
	if len(screens) == 0 {
		return nil
	}
	claimed, err := claimedAttempts(ctx, tx, a, slices.Collect(maps.Keys(screens))...)
	r.admitted = make(map[string]string, len(claimed))
	for attempt, session := range claimed {
		r.admitted[screens[attempt]] = session
	}
	return err
}
