package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// ABSPlaybackSessionStore implements abs.ABSPlaybackSessionStore on the
// abs_playback_sessions table (migration 143). Each row tracks one
// /abs/api/items/{id}/play session opened by an ABS-compatible client
// and is closed (closed_at set) when the client calls /session/{sid}/close.
type ABSPlaybackSessionStore struct {
	Pool *pgxpool.Pool
}

var _ abs.ListeningStatsStore = (*ABSPlaybackSessionStore)(nil)

// InsertPlaybackSession persists a new session row at play-start time.
func (s *ABSPlaybackSessionStore) InsertPlaybackSession(ctx context.Context, sess abs.ABSPlaybackSession) error {
	uid, err := strconv.Atoi(sess.UserID)
	if err != nil {
		return fmt.Errorf("abs_playback_session_store: invalid user_id %q: %w", sess.UserID, err)
	}
	var deviceInfo []byte
	if len(sess.DeviceInfo) > 0 {
		deviceInfo = sess.DeviceInfo
	}
	var apiKeyID *int64
	if sess.APIKeyID > 0 {
		id := sess.APIKeyID
		apiKeyID = &id
	}
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO abs_playback_sessions
		  (id, user_id, profile_id, content_id, media_file_id,
		   started_at, last_sync_at, time_listening_seconds, current_position_seconds,
		   library_id, device_info, media_player, play_method, start_time_seconds, duration_seconds,
		   sign_in_family_id, api_key_id)
		VALUES ($1, $2, $3, $4, $5, now(), now(), 0, $6, NULLIF($7, ''), $8, NULLIF($9, ''), $10, $6, $11, NULLIF($12, ''), $13)
		ON CONFLICT (id) DO NOTHING`,
		sess.ID,
		uid,
		sess.ProfileID,
		sess.ContentID,
		sess.MediaFileID,
		sess.CurrentPositionSeconds,
		sess.LibraryID,
		deviceInfo,
		sess.MediaPlayer,
		sess.PlayMethod,
		sess.DurationSeconds,
		sess.SignInFamilyID,
		apiKeyID,
	)
	if err != nil {
		return fmt.Errorf("abs_playback_session_store: insert: %w", err)
	}
	return nil
}

// sessionColumns are the columns scanSession reads, in its order.
const sessionColumns = `id, user_id, profile_id, content_id,
	       time_listening_seconds, current_position_seconds,
	       started_at, last_sync_at, closed_at, media_file_id,
	       client_session_id IS NOT NULL,
	       COALESCE(library_id, ''), device_info, COALESCE(media_player, ''), play_method,
	       start_time_seconds, duration_seconds,
	       COALESCE(sign_in_family_id, ''), COALESCE(api_key_id, 0),
	       COALESCE(transcode_node_id, 0), COALESCE(transcode_node_url, '')`

func scanSession(row pgx.Row) (abs.ABSPlaybackSession, error) {
	var sess abs.ABSPlaybackSession
	var uid int
	var deviceInfo []byte
	err := row.Scan(
		&sess.ID, &uid, &sess.ProfileID, &sess.ContentID,
		&sess.TimeListeningSeconds, &sess.CurrentPositionSeconds,
		&sess.StartedAt, &sess.LastSyncAt, &sess.ClosedAt, &sess.MediaFileID,
		&sess.ReportOnly,
		&sess.LibraryID, &deviceInfo, &sess.MediaPlayer, &sess.PlayMethod,
		&sess.StartTimeSeconds, &sess.DurationSeconds,
		&sess.SignInFamilyID, &sess.APIKeyID,
		&sess.TranscodeNodeID, &sess.TranscodeNodeURL,
	)
	if err != nil {
		return abs.ABSPlaybackSession{}, err
	}
	sess.UserID = strconv.Itoa(uid)
	if len(deviceInfo) > 0 {
		sess.DeviceInfo = deviceInfo
	}
	return sess, nil
}

// GetPlaybackSession fetches a session by its id. Returns abs.ErrNotFound
// when the row doesn't exist.
func (s *ABSPlaybackSessionStore) GetPlaybackSession(ctx context.Context, id string) (abs.ABSPlaybackSession, error) {
	sess, err := scanSession(s.Pool.QueryRow(ctx, `SELECT `+sessionColumns+` FROM abs_playback_sessions WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.ABSPlaybackSession{}, abs.ErrNotFound
	}
	if err != nil {
		return abs.ABSPlaybackSession{}, fmt.Errorf("abs_playback_session_store: get: %w", err)
	}
	return sess, nil
}

// reportedListeningSlackSeconds is how far a reported play's listening may
// run ahead of the time since its row began, for reporting delays.
const reportedListeningSlackSeconds = 60

// reportedPlayIdleSeconds matches the lifecycle sweep's idle window for
// reported plays: a row silent this long whose start was never recorded is
// one no sweep will end.
const reportedPlayIdleSeconds = 90

// updateReportedPlaySQL applies a report to the open play of a client
// session. Listening is the client's running total less the total the row
// began at, never negative, never more than the row's age allows, and never
// decreasing. The client's total only rises within its session, so a report
// whose total is below the highest one seen is an older one arriving late: it
// keeps the play alive but leaves the newer position. It returns the play and
// whether its lifecycle start was recorded.
const updateReportedPlaySQL = `
	UPDATE abs_playback_sessions s
	SET current_position_seconds = CASE
	        WHEN $5::double precision >= s.reported_listening_total THEN $4
	        ELSE s.current_position_seconds END,
	    reported_listening_total = GREATEST(s.reported_listening_total, $5::double precision),
	    time_listening_seconds   = GREATEST(s.time_listening_seconds,
	        GREATEST(LEAST(FLOOR($5::double precision - s.reported_listening_base),
	                       EXTRACT(EPOCH FROM now() - s.started_at) + $6), 0)::integer),
	    last_sync_at             = now()
	WHERE s.user_id = $1 AND s.profile_id = $2 AND s.client_session_id = $3 AND s.closed_at IS NULL
	RETURNING s.id, s.started_at, EXISTS (SELECT 1 FROM playback_session_lifecycle lc WHERE lc.session_id = s.id::uuid)`

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func updateReportedPlay(ctx context.Context, q queryRower, uid int, p abs.ReportedPlay) (abs.ReportedPlayState, bool, error) {
	var st abs.ReportedPlayState
	err := q.QueryRow(ctx, updateReportedPlaySQL, uid, p.ProfileID, p.ClientSessionID,
		p.PositionSeconds, p.ListeningSeconds, reportedListeningSlackSeconds).Scan(&st.ID, &st.StartedAt, &st.Announced)
	if errors.Is(err, pgx.ErrNoRows) {
		return abs.ReportedPlayState{}, false, nil
	}
	return st, err == nil, err
}

// UpdateReportedPlay applies a report to the client session's open reported
// play, in one statement. found is false when the client session has none.
func (s *ABSPlaybackSessionStore) UpdateReportedPlay(ctx context.Context, p abs.ReportedPlay) (abs.ReportedPlayState, bool, error) {
	uid, err := strconv.Atoi(p.UserID)
	if err != nil {
		return abs.ReportedPlayState{}, false, fmt.Errorf("abs_playback_session_store: invalid user_id %q: %w", p.UserID, err)
	}
	st, found, err := updateReportedPlay(ctx, s.Pool, uid, p)
	if err != nil {
		return abs.ReportedPlayState{}, false, fmt.Errorf("abs_playback_session_store: update reported play: %w", err)
	}
	return st, found, nil
}

// StartReportedPlay applies a report to the client session's open reported
// play, or starts one under newID unless the account already has maxOpen
// open, which an empty ID reports. It looks the open play up again under a
// per-account lock before admitting a new one, so concurrent first reports on
// different servers start one play, and the cap holds across the cluster.
// The account's silent rows whose start was never recorded are closed first:
// nothing announced them, no sweep will end them, and they would hold slots.
func (s *ABSPlaybackSessionStore) StartReportedPlay(ctx context.Context, p abs.ReportedPlay, newID string, maxOpen int) (abs.ReportedPlayState, error) {
	uid, err := strconv.Atoi(p.UserID)
	if err != nil {
		return abs.ReportedPlayState{}, fmt.Errorf("abs_playback_session_store: invalid user_id %q: %w", p.UserID, err)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return abs.ReportedPlayState{}, fmt.Errorf("abs_playback_session_store: start reported play: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	st, err := startReportedPlayTx(ctx, tx, uid, p, newID, maxOpen)
	if err != nil {
		return abs.ReportedPlayState{}, fmt.Errorf("abs_playback_session_store: start reported play: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return abs.ReportedPlayState{}, fmt.Errorf("abs_playback_session_store: start reported play commit: %w", err)
	}
	return st, nil
}

func startReportedPlayTx(ctx context.Context, tx pgx.Tx, uid int, p abs.ReportedPlay, newID string, maxOpen int) (abs.ReportedPlayState, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('abs_reported_plays', $1))`, uid); err != nil {
		return abs.ReportedPlayState{}, err
	}
	if st, found, err := updateReportedPlay(ctx, tx, uid, p); err != nil || found {
		return st, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE abs_playback_sessions s SET closed_at = now()
		WHERE s.user_id = $1 AND s.client_session_id IS NOT NULL AND s.closed_at IS NULL
		  AND s.last_sync_at < now() - make_interval(secs => $2)
		  AND NOT EXISTS (SELECT 1 FROM playback_session_lifecycle lc WHERE lc.session_id = s.id::uuid)`,
		uid, reportedPlayIdleSeconds); err != nil {
		return abs.ReportedPlayState{}, err
	}
	var open int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM abs_playback_sessions
		WHERE user_id = $1 AND client_session_id IS NOT NULL AND closed_at IS NULL`, uid).Scan(&open); err != nil {
		return abs.ReportedPlayState{}, err
	}
	if open >= maxOpen {
		return abs.ReportedPlayState{}, nil
	}
	st := abs.ReportedPlayState{ID: newID}
	d := p.Details
	err := tx.QueryRow(ctx, `
		INSERT INTO abs_playback_sessions
		  (id, user_id, profile_id, content_id, media_file_id, started_at, last_sync_at,
		   time_listening_seconds, current_position_seconds, client_session_id,
		   reported_listening_base, reported_listening_total,
		   library_id, device_info, media_player, play_method, start_time_seconds, duration_seconds)
		VALUES ($1, $2, $3, $4, $5, now(), now(), 0, $6, $7, GREATEST($8::double precision, 0), $8,
		        NULLIF($9, ''), $10, NULLIF($11, ''), $12, $13, $14)
		RETURNING started_at`,
		newID, uid, p.ProfileID, p.ContentID, p.MediaFileID, p.PositionSeconds, p.ClientSessionID, p.ListeningSeconds,
		d.LibraryID, nullableJSON(d.DeviceInfo), d.MediaPlayer, d.PlayMethod, d.StartTimeSeconds, d.DurationSeconds).Scan(&st.StartedAt)
	return st, err
}

// nullableJSON is raw as a JSONB parameter, SQL NULL when empty.
func nullableJSON(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// maxSessionListeningSeconds is the most listening one session row holds,
// the largest value its integer column takes.
const maxSessionListeningSeconds = math.MaxInt32

// RecordLocalSession records a local session a client synced as the session
// Audiobookshelf keeps for it (PlaybackSessionManager.syncLocalSession), once
// per client session. A client resends a session as it grows, and a session
// it first reported live (a reported play) may be uploaded later, so the
// upload updates the row the session already has: the caller's row with its
// id (an earlier upload, or a /play session the client kept offline), else
// the latest play reported under it. Otherwise it adds a closed row under the
// client's id. An id that is another account's or profile's session is
// refused, and nothing is written.
//
// An update credits the client's running listening total less the total the
// row began at, never lowering it; a copy carrying a lower total is an older
// one arriving late and leaves the newer position. Listening keeps whole
// seconds, as the column does. An open play keeps its report times, which
// its lifecycle runs on.
func (s *ABSPlaybackSessionStore) RecordLocalSession(ctx context.Context, ls abs.LocalSession) (bool, error) {
	uid, err := strconv.Atoi(ls.UserID)
	if err != nil {
		return false, fmt.Errorf("abs_playback_session_store: invalid user_id %q: %w", ls.UserID, err)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("abs_playback_session_store: record local session: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	owned, err := recordLocalSessionTx(ctx, tx, uid, ls)
	if err != nil {
		return false, fmt.Errorf("abs_playback_session_store: record local session: %w", err)
	}
	if !owned {
		return false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("abs_playback_session_store: record local session commit: %w", err)
	}
	return true, nil
}

func recordLocalSessionTx(ctx context.Context, tx pgx.Tx, uid int, ls abs.LocalSession) (bool, error) {
	// StartReportedPlay's lock: a first live report and an upload of the
	// same client session land one after the other.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('abs_reported_plays', $1))`, uid); err != nil {
		return false, err
	}
	listening := min(max(ls.ListeningSeconds, 0), maxSessionListeningSeconds)
	position := max(ls.PositionSeconds, 0)
	d := ls.Details
	var target string
	var owned bool
	err := tx.QueryRow(ctx, `
		SELECT id, user_id = $1 AND profile_id = $2 FROM abs_playback_sessions
		WHERE id = $3 OR (user_id = $1 AND profile_id = $2 AND client_session_id = $3)
		ORDER BY user_id = $1 AND profile_id = $2, started_at DESC, id
		LIMIT 1
		FOR UPDATE`, uid, ls.ProfileID, ls.ID).Scan(&target, &owned)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// A row of the session's own, under the client's id. Its times are
		// the client's, never later than now. It is report-only: the server
		// serves nothing for it.
		tag, err := tx.Exec(ctx, `
			INSERT INTO abs_playback_sessions
			  (id, user_id, profile_id, content_id, started_at, last_sync_at, closed_at,
			   time_listening_seconds, current_position_seconds, client_session_id,
			   reported_listening_base, reported_listening_total,
			   library_id, device_info, media_player, play_method, start_time_seconds, duration_seconds)
			VALUES ($1, $2, $3, $4, LEAST($7::timestamptz, now()),
			        LEAST(GREATEST($8::timestamptz, $7::timestamptz), now()), now(),
			        FLOOR($5::double precision)::integer, $6, $1, 0, $5,
			        NULLIF($9, ''), $10, NULLIF($11, ''), $12, $13, $14)
			ON CONFLICT (id) DO NOTHING`,
			ls.ID, uid, ls.ProfileID, ls.ContentID, listening, position, ls.StartedAt, ls.UpdatedAt,
			d.LibraryID, nullableJSON(d.DeviceInfo), d.MediaPlayer, d.PlayMethod, d.StartTimeSeconds, d.DurationSeconds)
		// No row means another account took the id meanwhile.
		return err == nil && tag.RowsAffected() == 1, err
	case err != nil:
		return false, err
	case !owned:
		return false, nil
	}
	_, err = tx.Exec(ctx, `
		UPDATE abs_playback_sessions s
		SET current_position_seconds = CASE
		        WHEN $2::double precision >= s.reported_listening_total THEN $3
		        ELSE s.current_position_seconds END,
		    time_listening_seconds   = GREATEST(s.time_listening_seconds,
		        GREATEST(FLOOR($2::double precision - s.reported_listening_base), 0)::integer),
		    reported_listening_total = GREATEST(s.reported_listening_total, $2::double precision),
		    last_sync_at             = CASE WHEN s.closed_at IS NULL THEN s.last_sync_at
		        ELSE GREATEST(s.last_sync_at, LEAST($4::timestamptz, now())) END,
		    library_id               = COALESCE(s.library_id, NULLIF($5, '')),
		    device_info              = COALESCE(s.device_info, $6),
		    media_player             = COALESCE(s.media_player, NULLIF($7, '')),
		    duration_seconds         = CASE WHEN s.duration_seconds > 0 THEN s.duration_seconds ELSE $8 END
		WHERE s.id = $1`,
		target, listening, position, ls.UpdatedAt, d.LibraryID, nullableJSON(d.DeviceInfo), d.MediaPlayer, d.DurationSeconds)
	return err == nil, err
}

// SyncPlaybackSession updates the position and accumulated listening time for
// an open session, and reports whether it was open. A closed session is left
// as it is (the WHERE closed_at IS NULL guard keeps a stale sync that arrives
// after close from overwriting its final state).
func (s *ABSPlaybackSessionStore) SyncPlaybackSession(ctx context.Context, id string, currentPositionSeconds float64, timeListeningSeconds int) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE abs_playback_sessions
		SET current_position_seconds = $2,
		    time_listening_seconds   = time_listening_seconds + $3,
		    last_sync_at             = now()
		WHERE id = $1 AND closed_at IS NULL`,
		id, currentPositionSeconds, timeListeningSeconds,
	)
	if err != nil {
		return false, fmt.Errorf("abs_playback_session_store: sync: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ClosePlaybackSession sets closed_at = now() for the given session, first
// applying the final sync when there is one, in the same statement. It reports
// whether this call closed the session: of concurrent or repeated closes, only
// one does, and only its final sync is applied.
func (s *ABSPlaybackSessionStore) ClosePlaybackSession(ctx context.Context, id string, final *abs.FinalSync) (bool, error) {
	var position float64
	var listening int
	if final != nil {
		position, listening = final.PositionSeconds, final.ListeningSeconds
	}
	tag, err := s.Pool.Exec(ctx, `
		UPDATE abs_playback_sessions
		SET closed_at                = now(),
		    current_position_seconds = CASE WHEN $2 THEN $3 ELSE current_position_seconds END,
		    time_listening_seconds   = time_listening_seconds + $4,
		    last_sync_at             = CASE WHEN $2 THEN now() ELSE last_sync_at END
		WHERE id = $1 AND closed_at IS NULL`,
		id, final != nil, position, listening,
	)
	if err != nil {
		return false, fmt.Errorf("abs_playback_session_store: close: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (s *ABSPlaybackSessionStore) CloseOpenSessionsForPrincipal(ctx context.Context, userID, profileID string) error {
	_, err := s.CloseOpenSessionsForPrincipalReturning(ctx, userID, profileID)
	return err
}

// CloseOpenSessionsForPrincipalReturning closes all open playback sessions for
// (userID, profileID) and returns the rows closed so callers can tear down
// mirrored native sessions and local/remote HLS transcodes.
func (s *ABSPlaybackSessionStore) CloseOpenSessionsForPrincipalReturning(ctx context.Context, userID, profileID string) ([]abs.ABSPlaybackSession, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_playback_session_store: invalid user id %q: %w", userID, err)
	}
	rows, err := s.Pool.Query(ctx, `
		UPDATE abs_playback_sessions
		SET closed_at = now()
		WHERE user_id = $1 AND profile_id = $2 AND closed_at IS NULL
		RETURNING `+sessionColumns,
		uid, profileID,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_playback_session_store: close principal sessions: %w", err)
	}
	defer rows.Close()
	var closed []abs.ABSPlaybackSession
	for rows.Next() {
		sess, scanErr := scanSession(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("abs_playback_session_store: scan closed session: %w", scanErr)
		}
		closed = append(closed, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_playback_session_store: iterate closed sessions: %w", err)
	}
	return closed, nil
}

// CloseOpenSessionsForFamilyReturning closes all open playback sessions opened
// by sign-in familyID for (userID, profileID) and returns the closed rows.
func (s *ABSPlaybackSessionStore) CloseOpenSessionsForFamilyReturning(ctx context.Context, userID, profileID, familyID string) ([]abs.ABSPlaybackSession, error) {
	if familyID == "" {
		return nil, nil
	}
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_playback_session_store: invalid user id %q: %w", userID, err)
	}
	rows, err := s.Pool.Query(ctx, `
		UPDATE abs_playback_sessions
		SET closed_at = now()
		WHERE user_id = $1 AND profile_id = $2 AND sign_in_family_id = $3 AND closed_at IS NULL
		RETURNING `+sessionColumns,
		uid, profileID, familyID,
	)
	if err != nil {
		return nil, fmt.Errorf("abs_playback_session_store: close family sessions: %w", err)
	}
	defer rows.Close()
	var closed []abs.ABSPlaybackSession
	for rows.Next() {
		sess, scanErr := scanSession(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("abs_playback_session_store: scan closed family session: %w", scanErr)
		}
		closed = append(closed, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_playback_session_store: iterate closed family sessions: %w", err)
	}
	return closed, nil
}

// ListListeningSessions returns a profile's sessions with listening time,
// open or closed, most recently updated first, and how many match in all.
func (s *ABSPlaybackSessionStore) ListListeningSessions(ctx context.Context, q abs.ListeningSessionQuery) ([]abs.ABSPlaybackSession, int, error) {
	uid, err := strconv.Atoi(q.UserID)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_playback_session_store: invalid user id %q: %w", q.UserID, err)
	}
	var from, before *time.Time
	if !q.StartedFrom.IsZero() {
		from = &q.StartedFrom
	}
	if !q.StartedBefore.IsZero() {
		before = &q.StartedBefore
	}
	where := `
		FROM abs_playback_sessions
		WHERE user_id = $1 AND profile_id = $2 AND time_listening_seconds > 0
		  AND ($3 = '' OR content_id = $3)
		  AND ($4::timestamptz IS NULL OR started_at >= $4)
		  AND ($5::timestamptz IS NULL OR started_at < $5)`
	args := []any{uid, q.ProfileID, q.ContentID, from, before}
	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT COUNT(*)`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("abs_playback_session_store: count listening sessions: %w", err)
	}
	page := ` ORDER BY last_sync_at DESC, id`
	if q.Limit > 0 {
		page += ` LIMIT $6 OFFSET $7`
		args = append(args, q.Limit, max(q.Offset, 0))
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+sessionColumns+where+page, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_playback_session_store: list listening sessions: %w", err)
	}
	defer rows.Close()
	out := make([]abs.ABSPlaybackSession, 0)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("abs_playback_session_store: scan listening session: %w", err)
		}
		out = append(out, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("abs_playback_session_store: list listening sessions: %w", err)
	}
	return out, total, nil
}

// GetListeningStats aggregates listening totals per book, per UTC calendar day,
// and per UTC weekday directly in SQL, fetching only recentLimit recent
// session rows.
func (s *ABSPlaybackSessionStore) GetListeningStats(ctx context.Context, userID, profileID string, recentLimit int, now time.Time) (abs.ListeningStatsSummary, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return abs.ListeningStatsSummary{}, fmt.Errorf("abs_playback_session_store: invalid user id %q: %w", userID, err)
	}
	summary := abs.ListeningStatsSummary{
		Items:     map[string]float64{},
		Days:      map[string]float64{},
		DayOfWeek: map[string]float64{},
	}
	itemRows, err := s.Pool.Query(ctx, `
		SELECT content_id, COALESCE(SUM(time_listening_seconds), 0)::double precision
		FROM abs_playback_sessions
		WHERE user_id = $1 AND profile_id = $2 AND time_listening_seconds > 0
		GROUP BY content_id`, uid, profileID)
	if err != nil {
		return abs.ListeningStatsSummary{}, fmt.Errorf("abs_playback_session_store: listening stats items: %w", err)
	}
	defer itemRows.Close()
	for itemRows.Next() {
		var contentID string
		var listened float64
		if err := itemRows.Scan(&contentID, &listened); err != nil {
			return abs.ListeningStatsSummary{}, fmt.Errorf("abs_playback_session_store: scan listening stats item: %w", err)
		}
		summary.Items[contentID] = listened
		summary.TotalTime += listened
	}
	if err := itemRows.Err(); err != nil {
		return abs.ListeningStatsSummary{}, fmt.Errorf("abs_playback_session_store: iterate listening stats items: %w", err)
	}

	dayRows, err := s.Pool.Query(ctx, `
		SELECT to_char(day_utc, 'YYYY-MM-DD'),
		       EXTRACT(DOW FROM day_utc)::int,
		       COALESCE(SUM(time_listening_seconds), 0)::double precision
		FROM (
			SELECT time_listening_seconds,
			       date_trunc('day', (CASE WHEN client_session_id IS NOT NULL THEN COALESCE(last_sync_at, started_at) ELSE started_at END) AT TIME ZONE 'UTC') AS day_utc
			FROM abs_playback_sessions
			WHERE user_id = $1 AND profile_id = $2 AND time_listening_seconds > 0
		) t
		GROUP BY day_utc`, uid, profileID)
	if err != nil {
		return abs.ListeningStatsSummary{}, fmt.Errorf("abs_playback_session_store: listening stats days: %w", err)
	}
	defer dayRows.Close()
	today := now.UTC().Format(time.DateOnly)
	for dayRows.Next() {
		var dateStr string
		var dow int
		var listened float64
		if err := dayRows.Scan(&dateStr, &dow, &listened); err != nil {
			return abs.ListeningStatsSummary{}, fmt.Errorf("abs_playback_session_store: scan listening stats day: %w", err)
		}
		summary.Days[dateStr] += listened
		if dow >= 0 && dow <= 6 {
			summary.DayOfWeek[time.Weekday(dow).String()] += listened
		}
		if dateStr == today {
			summary.Today += listened
		}
	}
	if err := dayRows.Err(); err != nil {
		return abs.ListeningStatsSummary{}, fmt.Errorf("abs_playback_session_store: iterate listening stats days: %w", err)
	}

	if recentLimit > 0 {
		recent, _, err := s.ListListeningSessions(ctx, abs.ListeningSessionQuery{
			UserID: userID, ProfileID: profileID, Limit: recentLimit,
		})
		if err != nil {
			return abs.ListeningStatsSummary{}, err
		}
		summary.RecentSessions = recent
	}
	return summary, nil
}
