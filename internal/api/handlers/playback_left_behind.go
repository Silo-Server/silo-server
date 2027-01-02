package handlers

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// A player that dies while paused (an app the system or the viewer closed)
// sends no stop, so its session would stay listed beside the one its device
// plays next until the 30-minute paused grace ends. The lifecycle sweep ends
// it once the device has moved on.
// docs/architecture/playback-lifecycle.md describes it.

// leftBehindExpirer ends a paused attempt its device left behind, judged
// under the lock that orders progress, so a report that lands first keeps it
// live. It reports whether this call stopped the attempt. planstore.Postgres
// provides it.
type leftBehindExpirer interface {
	ExpireLeftBehindAttempt(ctx context.Context, sessionID, stopID string, mediaFileID int) (bool, error)
}

// sweepLeftBehind ends one page of the paused sessions left behind by a device
// that has since started another, among those this server holds or no server
// holds. One whose media was sent lately goes on, as an AirPlay TV can fetch
// it while the phone that started it is silent.
func (h *PlaybackHandler) sweepLeftBehind(ctx context.Context, pool *pgxpool.Pool) {
	expirer, ok := h.PlanStoreV3.(leftBehindExpirer)
	if !ok || h.fileResolver == nil {
		// Without the files, audio-only sessions can't be told apart.
		return
	}
	candidates, err := loadLeftBehindCandidates(ctx, pool, h.heldNativeSessionIDs(), h.leftBehindCursor)
	if err != nil {
		slog.WarnContext(ctx, "left-behind session sweep failed", "component", "api", "error", err)
		return
	}
	// Sessions the sweep reads and leaves must not hold others behind them.
	h.leftBehindCursor = ""
	if len(candidates) == lifecycleSweepBatch {
		h.leftBehindCursor = candidates[len(candidates)-1].sessionID
	}
	if len(candidates) == 0 {
		return
	}
	sessions := make([]playback.Session, 0, len(candidates))
	for _, c := range candidates {
		sessions = append(sessions, playback.Session{ID: c.sessionID, UserID: c.userID, ProfileID: c.profileID})
	}
	deliveries, err := h.deliveryActivity(ctx, sessions)
	if err != nil {
		slog.WarnContext(ctx, "left-behind session sweep could not read node delivery", "component", "api", "error", err)
		return
	}
	files := h.pausedCandidateFiles(ctx, candidates)
	quietSince := time.Now().Add(-playback.PausedStreamSlotGrace)
	for _, c := range candidates {
		if ctx.Err() != nil {
			return
		}
		if deliveries[c.sessionID].Media.After(quietSince) {
			continue
		}
		if held, err := h.sessionMgr.GetSession(c.sessionID); err == nil && held.LastPlaybackAt.After(quietSince) {
			continue
		}
		h.endPausedSession(ctx, c, files[c.mediaFileID], "left_behind", func() (bool, error) {
			return expirer.ExpireLeftBehindAttempt(ctx, c.sessionID, leftBehindStopID(c.sessionID), c.mediaFileID)
		})
	}
}

// loadLeftBehindCandidates selects one page, by session id and after the given
// one, of the sessions playback.LeftBehindSQL holds for that this server holds
// (held) or no server synced within lifecycleHeldGrace. The claim checks the
// rule again under the attempt's lock.
func loadLeftBehindCandidates(ctx context.Context, pool *pgxpool.Pool, held []string, after string) ([]pausedTimeoutCandidate, error) {
	if held == nil {
		held = []string{} // NULL would never match ANY
	}
	rows, err := pool.Query(ctx, `
		SELECT lc.session_id::text, a.effective_media_file_id, lc.updated_at, lc.user_id, lc.profile_id
		FROM playback_session_lifecycle lc
		JOIN playback_v3_attempts a ON a.session_id = lc.session_id
		WHERE `+playback.LeftBehindSQL+`
		  AND (lc.session_id = ANY($2::uuid[]) OR NOT EXISTS (SELECT 1 FROM playback_sessions_sync s
				WHERE s.session_id = lc.session_id::text AND s.last_sync_at > NOW() - make_interval(secs => $3)))
		  AND ($5::text = '' OR lc.session_id > NULLIF($5::text, '')::uuid)
		ORDER BY lc.session_id
		LIMIT $4`, playback.PausedStreamSlotGrace.Seconds(), held, lifecycleHeldGrace.Seconds(), lifecycleSweepBatch, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (pausedTimeoutCandidate, error) {
		var c pausedTimeoutCandidate
		err := row.Scan(&c.sessionID, &c.mediaFileID, &c.pausedSince, &c.userID, &c.profileID)
		return c, err
	})
}
