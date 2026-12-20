package jellycompat

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// NativeSessionActivity bridges durable compatibility pings to the process
// owning each native playback session. Matching the deterministic pseudo-user
// checks both account and household profile, not just a session identifier.
func (d *DurableCompatPlaybackStore) NativeSessionActivity(ctx context.Context, sessions []playback.Session) (map[string]time.Time, error) {
	result := make(map[string]time.Time)
	if len(sessions) == 0 {
		return result, nil
	}
	ids := make([]string, 0, len(sessions))
	owners := make(map[string]string, len(sessions))
	for _, session := range sessions {
		if session.IsJellyfinCompat {
			ids = append(ids, session.ID)
			owners[session.ID] = PseudoUserID(session.UserID, session.ProfileID).String()
		}
	}
	if len(ids) == 0 {
		return result, nil
	}
	rows, err := d.pool.Query(ctx, `SELECT data->>'UpstreamSessionID', user_id, (data->>'UpdatedAt')::timestamptz FROM jellycompat_playback_sessions WHERE data->>'UpstreamSessionID'=ANY($1) AND expires_at>$2 AND COALESCE((data->>'Terminal')::boolean,false)=false`, ids, d.now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, owner string
		var stamp time.Time
		if err := rows.Scan(&id, &owner, &stamp); err != nil {
			return nil, err
		}
		if owners[id] == owner && stamp.After(result[id]) {
			result[id] = stamp
		}
	}
	return result, rows.Err()
}

// ClaimNativeSessionExpiry locks matching rows and retires only those still
// inactive. The row lock serializes with ping UPDATE: a winning ping prevents
// retirement; a winning retirement makes the later ping return NotFound.
//
// A candidate offered for stalled progress (ByProgress) is judged by the
// progress every server saves on its lifecycle row, by the database's clock
// (playback.SharedProgressSQL). That row is locked after the play's, which
// re-reads it, so progress saved while the claim waited is seen. One that
// another writer has locked is refused until the next sweep: waiting for it
// could time the whole batch out. Contact alone, such as a report repeating a
// paused position, must not keep a play nobody is progressing, and one server's
// stale copy must not end a play another is progressing. Unknown progress
// refuses it. For idle candidates, another server may still see progress or
// a pause. Compare those database timestamps to the database clock, allowing
// at least the save margin between progress writes and after a resume. A
// resume changes state before the next position can show movement. The
// startup grace already covers the initial progress timestamp.
// Distinguish a missing lifecycle row from one skipped because it is locked:
// only a missing row lets the grant timestamp decide on its own.
func (d *DurableCompatPlaybackStore) ClaimNativeSessionExpiry(ctx context.Context, candidates []playback.SessionExpiryCandidate) (map[string]bool, error) {
	ids := make([]string, len(candidates))
	owners := make([]string, len(candidates))
	cutoffs := make([]time.Time, len(candidates))
	byProgress := make([]bool, len(candidates))
	for i, c := range candidates {
		ids[i] = c.ID
		owners[i] = PseudoUserID(c.UserID, c.ProfileID).String()
		cutoffs[i] = c.InactiveBefore
		byProgress[i] = c.ByProgress
	}
	rows, err := d.pool.Query(ctx, `WITH candidates AS (
 SELECT * FROM unnest($1::text[],$2::text[],$3::timestamptz[],$5::boolean[]) AS c(native_id,owner,cutoff,by_progress)
 ), locked AS MATERIALIZED (
 SELECT p.id,(p.data->>'UpdatedAt')::timestamptz AS contact,c.native_id,c.cutoff,c.by_progress,
        lc.session_id AS lifecycle_id FROM jellycompat_playback_sessions p
 JOIN candidates c ON p.data->>'UpstreamSessionID'=c.native_id AND p.user_id=c.owner
 LEFT JOIN playback_session_lifecycle lc
 ON lc.session_id=CASE WHEN c.native_id ~ '^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$' THEN c.native_id::uuid END
 WHERE p.expires_at>$4 AND COALESCE((p.data->>'Terminal')::boolean,false)=false
 ORDER BY p.id FOR UPDATE OF p
 ), progress AS MATERIALIZED (
 SELECT lc.session_id,lc.state,lc.updated_at,`+playback.SharedProgressSQL+` AS activity
 FROM locked l JOIN playback_session_lifecycle lc ON lc.session_id=l.lifecycle_id
 ORDER BY lc.session_id FOR SHARE OF lc SKIP LOCKED
 ), eligible AS (
 SELECT c.native_id FROM candidates c LEFT JOIN locked l ON l.native_id=c.native_id
 LEFT JOIN progress p ON p.session_id=l.lifecycle_id
 GROUP BY c.native_id HAVING bool_and(CASE
   WHEN l.id IS NULL THEN true
   WHEN l.lifecycle_id IS NOT NULL AND p.session_id IS NULL THEN false
   WHEN l.by_progress THEN p.activity IS NOT NULL AND p.activity<=clock_timestamp()-make_interval(secs=>$6)
   WHEN p.state='paused' AND p.updated_at>clock_timestamp()-make_interval(secs=>$8) THEN false
   WHEN p.state='playing' AND p.updated_at>clock_timestamp()-make_interval(secs=>$7) THEN false
   ELSE l.contact<=l.cutoff AND (p.activity IS NULL OR
        p.activity<=clock_timestamp()-GREATEST($4::timestamptz-l.cutoff,make_interval(secs=>$7)))
 END)
 ), retired AS (
 UPDATE jellycompat_playback_sessions p SET data=jsonb_set(p.data,'{Terminal}','true'::jsonb)
 FROM locked l JOIN eligible e ON e.native_id=l.native_id WHERE p.id=l.id RETURNING p.id,p.compat_token,p.data->>'UpstreamSessionID' AS native_id
 ) SELECT e.native_id,COALESCE(r.id,''),COALESCE(r.compat_token,'') FROM eligible e LEFT JOIN retired r ON r.native_id=e.native_id`, ids, owners, cutoffs, d.now(), byProgress,
		(playback.NoProgressSessionGrace + playback.SharedProgressMargin).Seconds(),
		playback.SharedProgressMargin.Seconds(), playback.DefaultPausedSessionGrace.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]bool)
	type retiredPlay struct{ id, token, upstream string }
	var retired []retiredPlay
	for rows.Next() {
		var id, compatID, token string
		if err := rows.Scan(&id, &compatID, &token); err != nil {
			return nil, err
		}
		result[id] = true
		if compatID != "" {
			retired = append(retired, retiredPlay{compatID, token, id})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Keep an owner-only copy for late stop reports if the next read fails.
	// Only the bindings actually retired by this claim may become terminal.
	d.cacheMutationMu.Lock()
	defer d.cacheMutationMu.Unlock()
	for _, row := range retired {
		if play, ok := d.mem.Get(row.id); ok && play.CompatToken == row.token && play.UpstreamSessionID == row.upstream {
			_ = d.mem.HideFromRouting(row.id, row.token)
			d.clearPendingUpdates(row.id)
			d.clearUnpersisted(row.id)
		}
		d.invalidateValidation(row.id, row.token)
		d.bumpCacheGenerations(row.id, row.token)
	}
	return result, nil
}

// ExpireUpstreamSession hides the expired play before the native session's
// deny marker is written, so a client can negotiate a fresh play.
func (s *PlaybackSessionStore) ExpireUpstreamSession(upstreamSessionID string) {
	if upstreamSessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, play := range s.sessions {
		if play.UpstreamSessionID == upstreamSessionID && !play.Terminal {
			play.Terminal = true
			play.UpdatedAt = s.now()
			s.sessions[id] = play
		}
	}
}

// ExpireUpstreamSession runs after ClaimNativeSessionExpiry has retired any
// matching durable play. A stale copy may instead have moved to another
// upstream session. Evict it without writing a terminal marker that would
// mask the new binding if the database became unreachable after the claim.
func (d *DurableCompatPlaybackStore) ExpireUpstreamSession(upstreamSessionID string) {
	if d.pool == nil {
		d.mem.ExpireUpstreamSession(upstreamSessionID)
		return
	}
	play, ok := d.mem.FindByUpstreamSessionID(upstreamSessionID)
	if !ok {
		return
	}
	unlock := d.lockSessionMutation(play.ID)
	defer unlock()
	d.cacheMutationMu.RLock()
	defer d.cacheMutationMu.RUnlock()
	current, ok := d.mem.Get(play.ID)
	if !ok || current.UpstreamSessionID != upstreamSessionID || current.CompatToken != play.CompatToken {
		return
	}
	d.invalidateValidation(play.ID, play.CompatToken)
	// An owed attach must not put this expired binding back on the row.
	d.clearPendingUpdates(play.ID)
	if d.isUnpersisted(play.ID) {
		_ = d.mem.HideFromRouting(play.ID, play.CompatToken)
		d.bumpCacheGenerations(play.ID, play.CompatToken)
		return
	}
	d.mem.Delete(play.ID)
	d.recordCacheMutation(play.ID, play.CompatToken, true)
}
