// Package remotehistory keeps one profile history for native attempts
// participating in the same viewing. Each attempt keeps its own lifecycle.
package remotehistory

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type Output struct {
	SessionID string
	Writer    bool
	Yielding  bool
	Finishing bool
	// Follows is the leader's session. A screen that reached the group's
	// episode by itself has no reservation tying it to that viewing.
	Follows string
}

type Start struct {
	AttemptID       string
	SourceSessionID string
}

// Sync runs under the remote profile lock before publishing new commands.
// Reserve the destination before the first frame. A v3 start may send a
// heartbeat, fail, or be stopped before the controller hears back.
func Sync(ctx context.Context, tx pgx.Tx, userID int, profileID string, outputs []Output, starts []Start) error {
	var sessions, roles, sources, attempts, parents, followers, leaders []string
	for _, out := range outputs {
		if out.SessionID == "" {
			continue
		}
		sessions = append(sessions, out.SessionID)
		role := "follower"
		switch {
		case out.Yielding:
			role = "yield"
			sources = append(sources, out.SessionID)
		case out.Writer && out.Finishing:
			role = "finishing"
		case out.Writer:
			role = "writer"
		}
		roles = append(roles, role)
		if out.Follows != "" {
			followers = append(followers, out.SessionID)
			leaders = append(leaders, out.Follows)
			sources = append(sources, out.Follows)
		}
	}
	for _, start := range starts {
		sources = append(sources, start.SourceSessionID)
		attempts = append(attempts, start.AttemptID)
		parents = append(parents, start.SourceSessionID)
	}
	if len(sources) > 0 {
		// A move may follow an earlier promotion or restoration. Never change
		// the existing viewing ID to an intermediate player's session ID.
		_, err := tx.Exec(ctx, `
            INSERT INTO playback_remote_history (user_id,profile_id,playback_attempt_id,viewing_id,role)
            SELECT user_id,profile_id,playback_attempt_id,session_id,'writer'
            FROM playback_v3_attempts
            WHERE user_id=$1 AND profile_id=$2 AND session_id=ANY($3::text[]::uuid[])
            ON CONFLICT DO NOTHING`, userID, profileID, sources)
		if err != nil {
			return err
		}
	}
	if len(starts) > 0 {
		_, err := tx.Exec(ctx, `
            INSERT INTO playback_remote_history (user_id,profile_id,playback_attempt_id,viewing_id,role)
            SELECT h.user_id,h.profile_id,p.target,h.viewing_id,'waiting'
            FROM unnest($3::text[], $4::text[]) AS p(target,source)
            JOIN playback_v3_attempts a ON a.session_id=p.source::uuid
            JOIN playback_remote_history h USING (user_id, profile_id, playback_attempt_id)
            WHERE h.user_id=$1 AND h.profile_id=$2
            ON CONFLICT DO NOTHING`, userID, profileID, attempts, parents)
		if err != nil {
			return err
		}
	}
	if len(followers) > 0 {
		_, err := tx.Exec(ctx, `
            INSERT INTO playback_remote_history (user_id,profile_id,playback_attempt_id,viewing_id,role)
            SELECT h.user_id,h.profile_id,own.playback_attempt_id,h.viewing_id,'follower'
            FROM unnest($3::text[], $4::text[]) AS p(follower,leader)
            JOIN playback_v3_attempts own ON own.session_id=p.follower::uuid AND own.user_id=$1 AND own.profile_id=$2
            JOIN playback_v3_attempts a ON a.session_id=p.leader::uuid
            JOIN playback_remote_history h ON (h.user_id,h.profile_id,h.playback_attempt_id)=(a.user_id,a.profile_id,a.playback_attempt_id)
            WHERE h.user_id=$1 AND h.profile_id=$2
            ON CONFLICT DO NOTHING`, userID, profileID, followers, leaders)
		if err != nil {
			return err
		}
	}
	if err := reopenClosedViewings(ctx, tx, userID, profileID, sessions); err != nil {
		return err
	}
	return electWriters(ctx, tx, userID, profileID, sessions, roles)
}

// An unconfirmed screen may never play, so it cannot hold back the last
// confirmed screen's final history entry. If it plays after that stop, give
// it a viewing of its own. The closed one already has its only final entry
// and would drop the later stop as a replay. A move is not closed: its
// source leaves a checkpoint for the destination to continue.
func reopenClosedViewings(ctx context.Context, tx pgx.Tx, userID int, profileID string, sessions []string) error {
	_, err := tx.Exec(ctx, `
        WITH members AS (
            SELECT h.playback_attempt_id,h.viewing_id,h.role,a.session_id,a.stopped_at,
                   a.stopped_at IS NULL AND a.expires_at>NOW() AS live
            FROM playback_remote_history h
            JOIN playback_v3_attempts a USING (user_id,profile_id,playback_attempt_id)
            WHERE h.user_id=$1 AND h.profile_id=$2
        ), closed AS (
            SELECT viewing_id FROM members
            GROUP BY viewing_id
            HAVING bool_or(role IN ('writer','finishing') AND stopped_at IS NOT NULL)
               AND NOT bool_or(role IN ('writer','follower','yield','finishing') AND live)
        ), next AS (
            SELECT DISTINCT ON (viewing_id) viewing_id,session_id
            FROM members JOIN closed USING (viewing_id)
            WHERE role='waiting' AND live AND session_id=ANY($3::text[]::uuid[])
            ORDER BY viewing_id,playback_attempt_id
        )
        UPDATE playback_remote_history h SET viewing_id=next.session_id,updated_at=clock_timestamp()
        FROM next WHERE h.user_id=$1 AND h.profile_id=$2
          AND h.viewing_id=next.viewing_id AND h.role='waiting'`, userID, profileID, sessions)
	return err
}

func electWriters(ctx context.Context, tx pgx.Tx, userID int, profileID string, sessions, roles []string) error {
	// A lease or command can expire while the attempt still plays. Keep
	// those members eligible to rejoin, but never promote a stopped one.
	// A returning device can report itself as solo alongside a live leader.
	// Elect one writer for the viewing under the same profile lock.
	_, err := tx.Exec(ctx, `
        WITH active AS (
            SELECT id::uuid, role FROM unnest($3::text[], $4::text[]) AS outputs(id,role)
        ), members AS (
            SELECT h.playback_attempt_id,h.viewing_id,h.role,
                   active.role AS wanted,a.stopped_at,
                   a.stopped_at IS NULL AND a.expires_at>NOW() AS live
            FROM playback_remote_history h
            LEFT JOIN playback_v3_attempts a USING (user_id,profile_id,playback_attempt_id)
            LEFT JOIN active ON active.id=a.session_id
            WHERE h.user_id=$1 AND h.profile_id=$2 AND h.role NOT IN ('retired','yielded')
        ), survivors AS (
            -- A failed stop can leave a player running after the writer
            -- stopped. If the writer's reply was lost, the roster still
            -- calls every survivor a follower, even on later heartbeats.
            SELECT viewing_id,
                   bool_or(wanted IN ('writer','yield') AND live) AS has_writer
            FROM members
            GROUP BY viewing_id
            HAVING bool_or((role='finishing' AND stopped_at IS NOT NULL) OR (role='writer' AND wanted='follower'))
               AND NOT bool_or(wanted='finishing')
               AND bool_or(wanted IS NOT NULL AND live)
        ), candidates AS (
            SELECT m.*,
                CASE
                    -- A confirmed follower may deliver the last stop before
                    -- the next roster update. Keep it eligible for that stop,
                    -- never for live samples. Expiry alone is reversible.
                    WHEN m.role='follower' AND m.stopped_at IS NOT NULL THEN 'follower'
                    WHEN m.role='waiting' AND m.stopped_at IS NOT NULL THEN 'retired'
                    WHEN m.role IN ('waiting','follower') AND NOT m.live THEN 'waiting'
                    WHEN m.role='finishing' AND m.stopped_at IS NOT NULL THEN
                        CASE WHEN s.viewing_id IS NULL THEN m.role ELSE 'retired' END
                    WHEN m.wanted='follower' AND m.live AND NOT s.has_writer THEN 'writer'
                    -- While Stop Everywhere drains, roster leadership may
                    -- rotate. The original leader still owns the last sample.
                    WHEN m.role='follower' AND m.wanted='finishing' THEN m.role
                    WHEN m.wanted IS NOT NULL THEN m.wanted
                    WHEN m.role='yield' THEN 'yielded'
                    -- Unreported players may rejoin, but cannot keep the
                    -- active writer from finalizing a viewing on its own.
                    WHEN m.role='follower' THEN 'waiting'
                    ELSE m.role
                END AS proposed
            FROM members m LEFT JOIN survivors s USING (viewing_id)
        ), writers AS (
            SELECT DISTINCT ON (viewing_id) viewing_id,playback_attempt_id
            FROM candidates
            WHERE proposed IN ('writer','yield','finishing')
            ORDER BY viewing_id, CASE
                WHEN role='finishing' AND stopped_at IS NOT NULL THEN 0
                WHEN wanted IS NULL THEN 3
                WHEN role IN ('writer','yield','finishing') THEN 1
                ELSE 2
            END, playback_attempt_id
        ), changes AS (
            SELECT m.playback_attempt_id,
                CASE
                    WHEN m.proposed NOT IN ('writer','yield','finishing')
                         OR w.playback_attempt_id=m.playback_attempt_id THEN m.proposed
                    WHEN m.wanted IS NULL AND m.live THEN 'waiting'
                    WHEN m.wanted IS NULL THEN 'retired'
                    ELSE 'follower'
                END AS role
            FROM candidates m LEFT JOIN writers w USING (viewing_id)
        )
        UPDATE playback_remote_history h SET role=c.role,updated_at=clock_timestamp(),
            writer_since=CASE WHEN h.role IN ('waiting','follower') AND c.role IN ('writer','yield','finishing')
                              THEN clock_timestamp() ELSE h.writer_since END
        FROM changes c WHERE h.user_id=$1 AND h.profile_id=$2
          AND h.playback_attempt_id=c.playback_attempt_id AND h.role<>c.role`, userID, profileID, sessions, roles)
	if err != nil {
		return err
	}
	// Entries for a failed start may never have an attempt to cascade from.
	_, err = tx.Exec(ctx, `
        DELETE FROM playback_remote_history h WHERE h.user_id=$1 AND h.profile_id=$2
          AND updated_at < now()-interval '1 day'
          AND NOT EXISTS(SELECT FROM playback_v3_attempts a WHERE a.playback_attempt_id=h.playback_attempt_id)`, userID, profileID)
	return err
}

// Policy is read at the point of delivery, including on a different replica
// or after a worker restart. An empty ViewingID means ordinary playback.
type Policy struct {
	ViewingID    string
	Writer       bool
	Checkpoint   bool
	LastFollower bool
	WriterSince  time.Time
	StopID       string
}

func (p Policy) Accepts(at time.Time) bool {
	return p.Writer && !at.Before(p.WriterSince)
}

// AcceptsStop lets the source finish its checkpoint after the handoff.
// The durable stop receipt is the only write a yielded attempt retains.
func (p Policy) AcceptsStop(at time.Time, stopID string) bool {
	if stopID == "" || (p.StopID != "" && stopID != p.StopID) {
		return false
	}
	return (p.Writer || ((p.Checkpoint || p.LastFollower) && p.StopID == stopID)) && !at.Before(p.WriterSince)
}
