package handlers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The stop marker sweep covers a stop whose deny marker never reached Redis:
// the server that ended the session died while Redis stalled. The end itself
// is in PostgreSQL, so every API server compares the recent ones with their
// markers.

const (
	stopMarkerSweepInterval = 15 * time.Second
	stopMarkerSweepTimeout  = 10 * time.Second
	// stopMarkerSweepOverlap is how far a pass reaches back past the last
	// complete one, for an end that committed after that pass had looked.
	stopMarkerSweepOverlap = time.Minute
)

// stopMarkerSweep carries the start of the last pass that found every marker.
type stopMarkerSweep struct {
	pool     *pgxpool.Pool
	deny     *playback.StreamDeny
	complete time.Time
}

// startStopMarkerSweep runs the sweep until ctx ends. Without Redis there are
// no markers to restore.
func (h *PlaybackHandler) startStopMarkerSweep(ctx context.Context, pool *pgxpool.Pool) {
	if h.StreamDeny == nil {
		return
	}
	sweep := &stopMarkerSweep{pool: pool, deny: h.StreamDeny}
	go func() {
		ticker := time.NewTicker(stopMarkerSweepInterval)
		defer ticker.Stop()
		for {
			sweep.pass(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// pass restores the markers of the sessions stopped since the last complete
// pass. The first pass goes back as far as a stream token can live.
func (s *stopMarkerSweep) pass(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, stopMarkerSweepTimeout)
	defer cancel()
	began := time.Now()
	since := playback.MaxTokenTTL
	if !s.complete.IsZero() {
		since = min(since, began.Sub(s.complete)+stopMarkerSweepOverlap)
	}
	ids, err := revokedSessions(ctx, s.pool, since)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			slog.WarnContext(ctx, "stop marker sweep could not read the stopped sessions", "component", "api", "error", err)
		}
		return
	}
	if s.deny.Restore(ctx, ids) {
		s.complete = began
	}
}

// revokedSessions lists the sessions whose streams were revoked within since,
// newest first. Every end that stops a native attempt revokes its streams. An
// administrator's end always does, and the lifecycle row is all it leaves for a
// Jellyfin play, which has no attempt, or when the attempt could not be
// stopped. A Jellyfin client's own stop, an expiry and a method switch write no
// marker. Audiobookshelf plays have none. A Watch Party guest's stream is
// listed by its own row, because its attempt goes with the host's account or the
// media file. The age is the database's, like the
// times it is compared with.
func revokedSessions(ctx context.Context, pool *pgxpool.Pool, since time.Duration) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT session_id::text FROM (
			SELECT session_id, stopped_at AS ended_at FROM playback_v3_attempts
			WHERE stopped_at > NOW() - make_interval(secs => $1)
			UNION ALL
			SELECT session_id, updated_at FROM playback_session_lifecycle
			WHERE state = 'stopped' AND frontend <> $2 AND end_reason = $3
			  AND updated_at > NOW() - make_interval(secs => $1)
			UNION ALL
			SELECT session_id, GREATEST(revoked_at, ended_at) FROM watch_together_guest_streams
			WHERE session_id IS NOT NULL AND GREATEST(revoked_at, ended_at) > NOW() - make_interval(secs => $1)
		) ended
		GROUP BY session_id
		ORDER BY MAX(ended_at) DESC`,
		since.Seconds(), LifecycleFrontendABS, string(PlaybackEndTerminated))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
