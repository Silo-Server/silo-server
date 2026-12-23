package userdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// WatchProgress is an alias for the canonical type in userstore.
type WatchProgress = userstore.WatchProgress

// WatchHistoryEntry is an alias for the canonical type in userstore.
type WatchHistoryEntry = userstore.WatchHistoryEntry

// UpdateProgress stores the latest resume position, including backward seeks.
// Completion is a watched latch, and completing clears the resume position.
func UpdateProgress(db *sql.DB, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	return SetProgress(db, profileID, mediaItemID, position, duration, thresholds)
}

func SetProgress(db *sql.DB, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	_, err := setPlaybackProgress(db, profileID, mediaItemID, position, duration, thresholds, playbackOrder{}, nil, time.Time{})
	return err
}

// playbackOrder places a play's position among other writes. The zero value is
// a change a person made or a sync write, which always applies.
type playbackOrder struct {
	sample *userstore.PlaybackSample
	// always applies sample as it arrives, for a client whose reports carry no
	// order. The row still remembers the session.
	always bool
	// stop marks sample as an explicit stop's. It yields only to another
	// playback session that saved after this one last played.
	stop bool
	// late marks a sample that can arrive long after it was taken: a repeated
	// pause or an expired session. It can't bring back a row the viewer cleared
	// since, and it makes a stop's order also yield to a later write without a
	// session.
	late bool
}

// Explicit writes always apply, except a stop against another session that
// played later. A legacy report cannot establish order against an existing
// position. Only compare fractions when the saved date actually contains them.
const resumeWriteAllowedSQL = `(? OR CASE
 WHEN ? THEN NOT (COALESCE(watch_progress.resume_session_id <> ?, ?)
  AND COALESCE(watch_progress.resume_at_ns, CAST(strftime('%s', watch_progress.updated_at) AS INTEGER) * 1000000000) > ?)
 WHEN NOT ? THEN FALSE
 WHEN watch_progress.resume_at_ns IS NOT NULL THEN watch_progress.resume_at_ns < excluded.resume_at_ns
 WHEN instr(watch_progress.updated_at, '.') > 0 THEN julianday(watch_progress.updated_at) < julianday(?)
 ELSE julianday(watch_progress.updated_at) < julianday(?) END)`

// resumeWriteAllowedArgs are the parameters of resumeWriteAllowedSQL.
func resumeWriteAllowedArgs(order playbackOrder, at time.Time) []any {
	var sessionID string
	var playedNS int64
	if order.sample != nil {
		sessionID, playedNS = order.sample.SessionID, order.sample.AcceptedAt.UnixNano()
	}
	return []any{
		order.sample == nil || order.always, order.stop, sessionID, order.late, playedNS,
		order.sample != nil && !order.sample.AcceptedAt.IsZero(),
		at.UTC().Format(time.RFC3339Nano), at.UTC().Format(time.RFC3339),
	}
}

// notClearedSQL keeps a late sample from bringing back a row the viewer cleared
// since. A restored cutoff can lie ahead of the clock; it says nothing about what
// the viewer did, so it is ignored.
const notClearedSQL = `(COALESCE(hhi.hidden_before < ? OR hhi.hidden_before > ?, TRUE)
 OR EXISTS (SELECT 1 FROM watch_progress WHERE profile_id = ? AND media_item_id = ?))`

func notClearedArgs(order playbackOrder, profileID, mediaItemID string) []any {
	var since *string
	if order.late && order.sample != nil && !order.sample.AcceptedAt.IsZero() {
		since = new(order.sample.AcceptedAt.UTC().Format(time.RFC3339))
	}
	return []any{since, time.Now().UTC().Format(time.RFC3339), profileID, mediaItemID}
}

// As in Postgres, the Unix epoch sorts a recovered legacy sample before
// every stamped heartbeat, without changing the date shown to the viewer.
func resumeOrderNS(at time.Time, sample *userstore.PlaybackSample) int64 {
	if sample != nil && sample.AcceptedAt.IsZero() {
		return 0
	}
	return at.UnixNano()
}

// Keep the exact sample time separate from the whole-second visible timestamp.
// For rows without a sample time, julianday handles fractional Jellyfin writes.
func setPlaybackProgress(db preferenceSettingsExecutor, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds, order playbackOrder, hints *userstore.VersionHints, at time.Time) (bool, error) {
	raw := position
	position, completed, skip := userstore.ResolveProgressState(position, duration, thresholds)
	sample := order.sample
	if skip || sample.Holds(raw, completed) {
		return false, nil
	}
	var sessionID string
	if sample != nil {
		sessionID = sample.SessionID
	}
	if sample != nil && !order.stop && !sample.AcceptedAt.IsZero() {
		at = sample.AcceptedAt
	} else if at.IsZero() {
		at = time.Now()
	}
	resumeNS := at.UnixNano()
	if !order.always {
		resumeNS = resumeOrderNS(at, sample)
	}
	if order.stop {
		// A stop keeps the time its session last played, not when it arrived.
		// The extra nanosecond keeps it apart from that session's own last
		// heartbeat, which clear_replaced_resume_sample would take for an
		// unstamped write.
		resumeNS = sample.AcceptedAt.UnixNano() + 1
	}
	var fileID *int
	var resolution, codec *string
	var edition any
	var hdr *bool
	var filePosition *float64
	if hints != nil {
		fileID, resolution, hdr, codec, edition = &hints.FileID, &hints.Resolution, &hints.HDR, &hints.CodecVideo, nilIfBlank(hints.EditionKey)
		if !completed {
			filePosition = hints.FilePositionSeconds
		}
	}
	stamp := at.UTC().Format(time.RFC3339)
	query := `
		INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, resume_at_ns, resume_session_id,
			last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ` + visibleTimestampSQL + `
		FROM (SELECT 1) seed
		LEFT JOIN hidden_history_items hhi
		  ON hhi.profile_id = ?
		 AND hhi.media_item_id = ?
		WHERE ` + notClearedSQL + `
		ON CONFLICT(profile_id, media_item_id) DO UPDATE SET
			position_seconds = excluded.position_seconds,
			duration_seconds = excluded.duration_seconds,
			completed = watch_progress.completed OR excluded.completed,
			resume_at_ns = CASE WHEN ? AND watch_progress.resume_session_id = excluded.resume_session_id
				THEN MAX(excluded.resume_at_ns, watch_progress.resume_at_ns + 1) ELSE excluded.resume_at_ns END,
			resume_session_id = excluded.resume_session_id,
			last_file_id = CASE WHEN ? THEN excluded.last_file_id ELSE watch_progress.last_file_id END,
			last_resolution = CASE WHEN ? THEN excluded.last_resolution ELSE watch_progress.last_resolution END,
			last_hdr = CASE WHEN ? THEN excluded.last_hdr ELSE watch_progress.last_hdr END,
			last_codec_video = CASE WHEN ? THEN excluded.last_codec_video ELSE watch_progress.last_codec_video END,
			last_edition_key = CASE WHEN ? THEN excluded.last_edition_key ELSE watch_progress.last_edition_key END,
			last_file_position_seconds = excluded.last_file_position_seconds,
			updated_at = excluded.updated_at,
			event_at = excluded.updated_at
		WHERE ` + resumeWriteAllowedSQL
	hasHints := hints != nil
	args := []any{
		profileID, mediaItemID, position, duration, completed, resumeNS, sessionID,
		fileID, resolution, hdr, codec, edition, filePosition, stamp, stamp, profileID, mediaItemID,
	}
	args = append(args, notClearedArgs(order, profileID, mediaItemID)...)
	args = append(args, order.stop, hasHints, hasHints, hasHints, hasHints, hasHints)
	result, err := db.Exec(query, append(args, resumeWriteAllowedArgs(order, at)...)...)
	if err != nil {
		return false, fmt.Errorf("setting progress: %w", err)
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// SetProgressAt writes progress using an explicit timestamp and completion state.
func SetProgressAt(db *sql.DB, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) error {
	return NewSQLiteUserStore(db).SetProgressAt(context.Background(), profileID, mediaItemID, position, duration, completed, updatedAt)
}

func (s *SQLiteUserStore) SetProgressAt(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) error {
	_, err := s.setDatedProgress(ctx, profileID, mediaItemID, position, duration, completed, updatedAt, false)
	return err
}

func SetProgressIfNewer(db *sql.DB, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) (bool, error) {
	return NewSQLiteUserStore(db).SetProgressIfNewer(context.Background(), profileID, mediaItemID, position, duration, completed, updatedAt)
}

func (s *SQLiteUserStore) SetProgressIfNewer(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) (bool, error) {
	return s.setDatedProgress(ctx, profileID, mediaItemID, position, duration, completed, updatedAt, true)
}

// Keep the device date for offline ordering. An event older than a clock
// reading we already have cannot be in the future. This saves a round trip
// per historical item in an import, even when the API clock runs ahead.
func (s *SQLiteUserStore) setDatedProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time, onlyNewer bool) (bool, error) {
	if floor := s.offlineClockFloor.Load(); floor != nil && !updatedAt.IsZero() && !updatedAt.After(*floor) {
		return writeDatedProgress(s.db, onlyNewer, profileID, mediaItemID, position, duration, completed, updatedAt, updatedAt)
	}
	var applied bool
	err := s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, at time.Time) error {
		s.offlineClockFloor.Store(&at)
		resumeAt := at
		if updatedAt.IsZero() {
			updatedAt = at
		} else if updatedAt.Before(at) {
			resumeAt = updatedAt
		}
		var err error
		applied, err = writeDatedProgress(tx, onlyNewer, profileID, mediaItemID, position, duration, completed, updatedAt, resumeAt)
		return err
	})
	return applied && err == nil, err
}

func writeDatedProgress(db preferenceSettingsExecutor, onlyNewer bool, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt, resumeAt time.Time) (bool, error) {
	if position < 0 {
		position = 0
	}
	if duration < 0 {
		duration = 0
	}
	if completed {
		position = 0
	}
	updatedAtText := updatedAt.UTC().Format(time.RFC3339)
	suppressed, err := historyIsHidden(db, profileID, mediaItemID, updatedAtText)
	if err != nil {
		return false, err
	}
	if suppressed {
		return false, nil
	}
	// event_at is the LWW comparison key (the clamped client event time); the
	// synced_seq cursor is stamped server-side by the watch_progress triggers.
	res, err := db.Exec(`
		INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, event_at, resume_at_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(profile_id, media_item_id) DO UPDATE SET
			position_seconds = excluded.position_seconds,
			duration_seconds = excluded.duration_seconds,
			completed = watch_progress.completed OR excluded.completed,
			updated_at = excluded.updated_at,
			event_at = excluded.event_at,
			resume_at_ns = excluded.resume_at_ns, resume_session_id = NULL, last_file_position_seconds = NULL
		WHERE NOT ? OR excluded.event_at > watch_progress.event_at
	`, profileID, mediaItemID, position, duration, completed, updatedAtText, updatedAtText, resumeAt.UnixNano(), onlyNewer)
	if err != nil {
		return false, fmt.Errorf("setting dated progress: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// LatchCompletion checks the cutoff in the update itself, so a mark unwatched
// that commits after SetProgressIfNewer's own check still wins. The update
// trigger advances synced_seq. Postgres also leaves audiobooks out, because
// Audiobookshelf clients can undo a completion without a cutoff; they never
// write to this store. It leaves every multipart video out too. Without a
// catalog this store recognizes one only by progress inside a part.
func (s *SQLiteUserStore) LatchCompletion(ctx context.Context, profileID, mediaItemID string, completedAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE watch_progress
		SET completed = 1
		WHERE profile_id = ?1 AND media_item_id = ?2
		  AND completed = 0
		  AND last_file_position_seconds IS NULL
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items
			WHERE profile_id = ?1
			  AND media_item_id = ?2
			  AND hidden_before >= ?3
		  )
	`, profileID, mediaItemID, completedAt.UTC().Format(time.RFC3339))
	if err != nil {
		return false, fmt.Errorf("latching completion: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// markWatchedProgressSQL upserts one completed progress row, honoring the
// hidden-history watermark.
const markWatchedProgressSQL = `
		INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, resume_at_ns, updated_at)
		SELECT ?, ?, 0, ?, 1, ?, ` + visibleTimestampSQL + `
		FROM (SELECT 1) seed
		LEFT JOIN hidden_history_items hhi
		  ON hhi.profile_id = ?
		 AND hhi.media_item_id = ?
		WHERE true
		ON CONFLICT(profile_id, media_item_id) DO UPDATE SET
			position_seconds = 0,
			duration_seconds = excluded.duration_seconds,
			completed = 1,
			resume_at_ns = excluded.resume_at_ns,
			resume_session_id = NULL,
			last_file_position_seconds = NULL,
			updated_at = excluded.updated_at,
			event_at = excluded.updated_at
	`

// markWatchedBatchProgressSQL is markWatchedProgressSQL with one difference: a
// zero duration leaves any known duration in place. The batch path now also
// serves jellycompat's series mark-played, which supplies no durations and
// previously ran through MarkProgressBatch without touching the column.
const markWatchedBatchProgressSQL = `
		INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, resume_at_ns, updated_at)
		SELECT ?, ?, 0, ?, 1, ?, ` + visibleTimestampSQL + `
		FROM (SELECT 1) seed
		LEFT JOIN hidden_history_items hhi
		  ON hhi.profile_id = ?
		 AND hhi.media_item_id = ?
		WHERE ` + notClearedSQL + `
		ON CONFLICT(profile_id, media_item_id) DO UPDATE SET
			position_seconds = 0,
			duration_seconds = CASE
				WHEN excluded.duration_seconds > 0 THEN excluded.duration_seconds
				ELSE watch_progress.duration_seconds
			END,
			completed = 1,
			resume_at_ns = excluded.resume_at_ns,
			resume_session_id = NULL,
			last_file_position_seconds = NULL,
			updated_at = excluded.updated_at,
			event_at = excluded.updated_at
 WHERE (NOT watch_progress.completed OR (watch_progress.position_seconds > 0 AND ?) OR EXISTS (
  SELECT 1 FROM hidden_history_items hhi
  WHERE hhi.profile_id = watch_progress.profile_id AND hhi.media_item_id = watch_progress.media_item_id
  AND watch_progress.updated_at <= hhi.hidden_before
 )) AND ` + resumeWriteAllowedSQL + `
 RETURNING media_item_id
	`

// addVisibleHistorySQL inserts one history row at a watermark-adjusted
// timestamp and returns the timestamp actually stored.
const addVisibleHistorySQL = `
		INSERT INTO watch_history (id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
		SELECT ?, ?, ?, ` + visibleTimestampSQL + `, ?, ?, ?, ?
		FROM (SELECT 1) seed
		LEFT JOIN hidden_history_items hhi
		  ON hhi.profile_id = ?
		 AND hhi.media_item_id = ?
		WHERE true
		ON CONFLICT (id) DO UPDATE SET completed = 1,
			watched_at = CASE WHEN EXISTS (
				SELECT 1 FROM hidden_history_items h
				WHERE h.profile_id = watch_history.profile_id
				  AND h.media_item_id = watch_history.media_item_id
				  AND watch_history.watched_at <= h.hidden_before
			) THEN excluded.watched_at ELSE watch_history.watched_at END
		WHERE NOT watch_history.completed AND excluded.completed
		RETURNING watched_at
	`

// MarkWatchedBatch skips already-completed visible targets atomically with
// the progress write and records history only for changed targets, so a canceled series mark rolls back to
// "nothing marked" rather than stranding a partial subset. SQLite round-trips
// are local and cheap, so this reuses the same per-row statements as the
// single-item path and buys atomicity rather than fewer queries.
//
// Unlike most of this package it honors ctx: cancellation safety is the whole
// point of the transaction, and a caller that disconnects mid-mark must leave
// the series untouched rather than half-watched.
func (s *SQLiteUserStore) MarkWatchedBatch(
	ctx context.Context,
	profileID string,
	targets []userstore.MarkWatchedTarget,
	entries []userstore.WatchHistoryEntry,
) ([]userstore.WatchHistoryEntry, error) {
	if len(targets) == 0 {
		return nil, nil
	}

	var written []userstore.WatchHistoryEntry
	err := s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, at time.Time) error {
		var err error
		written, err = markWatchedBatchTx(ctx, tx, profileID, targets, entries, at, playbackOrder{})
		return err
	})
	if err != nil {
		return nil, err
	}
	return written, nil
}

func markWatchedBatchTx(ctx context.Context, tx preferenceSettingsExecutor, profileID string, targets []userstore.MarkWatchedTarget, entries []userstore.WatchHistoryEntry, writtenAt time.Time, order playbackOrder) ([]userstore.WatchHistoryEntry, error) {
	resumeNS := writtenAt.UnixNano()
	if !order.stop {
		resumeNS = resumeOrderNS(writtenAt, order.sample)
	}
	now := writtenAt.UTC().Format(time.RFC3339)
	seen := make(map[string]struct{}, len(targets))
	marked := make(map[string]bool, len(targets))
	for _, target := range targets {
		mediaItemID := strings.TrimSpace(target.MediaItemID)
		if mediaItemID == "" {
			continue
		}
		if _, ok := seen[mediaItemID]; ok {
			continue
		}
		seen[mediaItemID] = struct{}{}
		duration := target.DurationSeconds
		if duration < 0 {
			duration = 0
		}
		var markedID string
		err := tx.QueryRowContext(ctx, markWatchedBatchProgressSQL,
			slices.Concat([]any{profileID, mediaItemID, duration, resumeNS, now, now, profileID, mediaItemID},
				notClearedArgs(order, profileID, mediaItemID), []any{target.RecordRewatch}, resumeWriteAllowedArgs(order, writtenAt))...,
		).Scan(&markedID)
		if order.sample != nil && errors.Is(err, sql.ErrNoRows) {
			// A newer seek can keep its position while this play completes.
			err = tx.QueryRowContext(ctx, `UPDATE watch_progress SET completed = 1
				WHERE profile_id = ? AND media_item_id = ? AND completed = 0 RETURNING media_item_id`, profileID, mediaItemID).Scan(&markedID)
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("marking watched batch: %w", err)
		}
		marked[markedID] = true
		if target.EventAt != nil {
			// Keep the explicit date separate from updated_at stamping, within this
			// same transaction. This also preserves a repeated historical date.
			if _, err := tx.ExecContext(ctx, "UPDATE watch_progress SET event_at = ? WHERE profile_id = ? AND media_item_id = ?", target.EventAt.UTC().Format(time.RFC3339Nano), profileID, mediaItemID); err != nil {
				return nil, fmt.Errorf("setting batch progress date: %w", err)
			}
		}
	}

	written := make([]userstore.WatchHistoryEntry, 0, len(entries))
	for _, entry := range entries {
		if !marked[strings.TrimSpace(entry.MediaItemID)] {
			continue
		}
		if entry.ID == "" {
			entry.ID = generateUUID()
		}
		if entry.WatchedAt == "" {
			entry.WatchedAt = now
		}
		if entry.Source == "" {
			entry.Source = userstore.WatchHistorySourceLegacy
		}
		identityJSON, err := json.Marshal(entry.Identity)
		if err != nil {
			return nil, fmt.Errorf("marshaling watch identity: %w", err)
		}
		if err := tx.QueryRowContext(ctx, addVisibleHistorySQL,
			entry.ID, entry.ProfileID, entry.MediaItemID, entry.WatchedAt, entry.WatchedAt,
			entry.DurationSeconds, entry.Completed, entry.Source, string(identityJSON),
			entry.ProfileID, entry.MediaItemID,
		).Scan(&entry.WatchedAt); err != nil {
			return nil, fmt.Errorf("adding visible history batch: %w", err)
		}
		written = append(written, entry)
	}

	return written, nil
}

// MarkWatched creates or replaces progress with a completed entry.
func MarkWatched(db *sql.DB, profileID, mediaItemID string, duration float64) error {
	return NewSQLiteUserStore(db).MarkWatched(context.Background(), profileID, mediaItemID, duration)
}

func (s *SQLiteUserStore) MarkWatched(ctx context.Context, profileID, mediaItemID string, duration float64) error {
	if duration < 0 {
		duration = 0
	}

	return s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, at time.Time) error {
		now := at.UTC().Format(time.RFC3339)
		_, err := tx.ExecContext(ctx, markWatchedProgressSQL, profileID, mediaItemID, duration, at.UnixNano(), now, now, profileID, mediaItemID)
		return err
	})
}

// ClearProgress removes any saved resume or watched state for an item.
func ClearProgress(db *sql.DB, profileID, mediaItemID string) error {
	_, err := db.Exec(
		`DELETE FROM watch_progress WHERE profile_id = ? AND media_item_id = ?`,
		profileID,
		mediaItemID,
	)
	if err != nil {
		return fmt.Errorf("clearing progress: %w", err)
	}
	return nil
}

// ClearResumePosition sets a visible resume position to 0 and reports whether
// there was one, in one conditional UPDATE. Its timestamps only move forward:
// event_at becomes the later of at and event_at, and updated_at is raised to
// at least that because the stamp trigger copies updated_at into an unchanged
// event_at. The comparisons use julianday() rather than MAX(): the column text
// mixes whole-second and fractional RFC 3339 values (the Jellyfin path writes
// fractions), and as text "…:50Z" sorts after the earlier "…:50.220Z". at
// stays whole-second, as the other native writes are, for the text comparison
// against hidden_before.
func ClearResumePosition(db *sql.DB, profileID, mediaItemID string, at time.Time) (bool, error) {
	return NewSQLiteUserStore(db).ClearResumePosition(context.Background(), profileID, mediaItemID, at)
}

func clearResumePosition(db preferenceSettingsExecutor, profileID, mediaItemID string, at, stamp time.Time) (bool, error) {
	atText := at.UTC().Format(time.RFC3339)
	result, err := db.Exec(`
		UPDATE watch_progress
		SET position_seconds = 0,
			-- A tie looks like an unstamped write to clear_replaced_resume_sample.
			resume_at_ns = MAX(?4, COALESCE(resume_at_ns + 1, ?4)),
			resume_session_id = NULL,
			last_file_position_seconds = NULL,
			updated_at = CASE
				WHEN julianday(updated_at) >= julianday(?1)
				  AND julianday(updated_at) >= julianday(COALESCE(event_at, updated_at)) THEN updated_at
				WHEN julianday(COALESCE(event_at, updated_at)) >= julianday(?1) THEN COALESCE(event_at, updated_at)
				ELSE ?1
			END,
			event_at = CASE
				WHEN julianday(COALESCE(event_at, updated_at)) >= julianday(?1) THEN COALESCE(event_at, updated_at)
				ELSE ?1
			END
		WHERE profile_id = ?2 AND media_item_id = ?3
		  AND position_seconds > 0
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = watch_progress.profile_id
			  AND hhi.media_item_id = watch_progress.media_item_id
			  AND watch_progress.updated_at <= hhi.hidden_before
		  )`,
		atText, profileID, mediaItemID, stamp.UnixNano(),
	)
	if err != nil {
		return false, fmt.Errorf("clearing resume position: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("clearing resume position: %w", err)
	}
	return affected > 0, nil
}

// MarkProgressBatch marks every (profile, media_item_id) pair as completed in a
// single SQLite statement.
func MarkProgressBatch(db *sql.DB, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	mediaItemIDs = compactText(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	updatedAtText := updatedAt.UTC().Format(time.RFC3339)
	targetValues := make([]string, len(mediaItemIDs))
	args := make([]any, 0, len(mediaItemIDs)+5)
	for i, mediaItemID := range mediaItemIDs {
		targetValues[i] = "(?)"
		args = append(args, mediaItemID)
	}
	args = append(args, updatedAtText, updatedAtText, profileID, profileID, updatedAt.UnixNano())
	if _, err := db.Exec(`
		WITH target(media_item_id) AS (
			VALUES `+strings.Join(targetValues, ",")+`
		),
		visible AS (
			SELECT
				t.media_item_id,
				`+visibleTimestampSQL+` AS updated_at
			FROM target t
			LEFT JOIN hidden_history_items hhi
			  ON hhi.profile_id = ?
			 AND hhi.media_item_id = t.media_item_id
		)
		INSERT INTO watch_progress (profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, resume_at_ns)
		SELECT ?, media_item_id, 0, 0, 1, updated_at, ?
		FROM visible
		WHERE true
		ON CONFLICT(profile_id, media_item_id) DO UPDATE SET
			completed = 1,
			position_seconds = 0,
			resume_at_ns = excluded.resume_at_ns,
			resume_session_id = NULL,
			last_file_position_seconds = NULL,
			updated_at = excluded.updated_at
		WHERE watch_progress.completed != 1
		   OR watch_progress.updated_at < excluded.updated_at
	`, args...); err != nil {
		return fmt.Errorf("marking progress batch: %w", err)
	}
	return nil
}

// ClearProgressBatch resets every (profile, media_item_id) pair to
// completed=false, position=0 in a single statement. SQLite supports IN(...)
// with placeholders so this is truly one UPDATE.
func ClearProgressBatch(db *sql.DB, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	mediaItemIDs = compactText(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	updatedAtText := updatedAt.UTC().Format(time.RFC3339)
	placeholders := make([]string, len(mediaItemIDs))
	args := make([]any, 0, len(mediaItemIDs)+2)
	args = append(args, updatedAtText, profileID)
	for i, mediaItemID := range mediaItemIDs {
		placeholders[i] = "?"
		args = append(args, mediaItemID)
	}
	// Clear partially-watched rows (completed = 0 with position_seconds > 0)
	// in addition to fully-completed ones — the prior single-item ClearProgress
	// path DELETE-d unconditionally, so any non-default state must be cleared.
	// Skip rows already in the target state (completed = 0 AND
	// position_seconds = 0) to avoid pointless writes.
	if _, err := db.Exec(`
		UPDATE watch_progress
		SET completed = 0, position_seconds = 0, last_file_position_seconds = NULL, updated_at = ?
		WHERE profile_id = ?
		  AND media_item_id IN (`+strings.Join(placeholders, ",")+`)
		  AND (completed = 1 OR position_seconds <> 0)`,
		args...,
	); err != nil {
		return fmt.Errorf("clear progress batch: %w", err)
	}
	return nil
}

// UpdateProgressHints writes the version hints of an existing progress row. It
// matches no row when no hint changed: the stamp trigger restamps synced_seq on
// every update, which would resend an unchanged row to every offline-sync device.
func UpdateProgressHints(ctx context.Context, db *sql.DB, profileID, mediaItemID string, hints userstore.VersionHints) error {
	_, err := db.ExecContext(ctx, `
		UPDATE watch_progress
		SET last_file_id = ?1, last_resolution = ?2, last_hdr = ?3, last_codec_video = ?4, last_edition_key = ?5
		WHERE profile_id = ?6 AND media_item_id = ?7
		  AND (last_file_id IS NOT ?1 OR last_resolution IS NOT ?2 OR last_hdr IS NOT ?3
		       OR last_codec_video IS NOT ?4 OR last_edition_key IS NOT ?5)`,
		hints.FileID, hints.Resolution, hints.HDR, hints.CodecVideo, nilIfBlank(hints.EditionKey),
		profileID, mediaItemID,
	)
	if err != nil {
		return fmt.Errorf("updating progress hints: %w", err)
	}
	return nil
}

// GetProgress returns progress for a specific item, or nil if not found.
func GetProgress(db *sql.DB, profileID, mediaItemID string) (*WatchProgress, error) {
	query := `
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM watch_progress
		WHERE profile_id = ? AND media_item_id = ?
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = watch_progress.profile_id
			  AND hhi.media_item_id = watch_progress.media_item_id
			  AND watch_progress.updated_at <= hhi.hidden_before
		  )
	`
	var wp WatchProgress
	err := db.QueryRow(query, profileID, mediaItemID).Scan(
		&wp.ProfileID, &wp.MediaItemID, &wp.PositionSeconds,
		&wp.DurationSeconds, &wp.Completed, &wp.UpdatedAt,
		&wp.LastFileID, &wp.LastResolution, &wp.LastHDR, &wp.LastCodecVideo, &wp.LastEditionKey, &wp.FilePositionSeconds,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting progress: %w", err)
	}
	return &wp, nil
}

// progressVisibleFrom is the profile scope (first ? = profile_id) and
// hidden-item exclusion every progress listing shares.
const progressVisibleFrom = `
		FROM watch_progress
		WHERE profile_id = ?
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = watch_progress.profile_id
			  AND hhi.media_item_id = watch_progress.media_item_id
			  AND watch_progress.updated_at <= hhi.hidden_before
		  )`

// progressListSelect is the projection plus progressVisibleFrom; callers
// append the status predicate, any window predicate, ORDER BY, and LIMIT.
const progressListSelect = `
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds` + progressVisibleFrom

// progressStatusPredicate is the `AND ...` clause for a status filter; empty
// for "all" or "".
func progressStatusPredicate(status string) string {
	switch status {
	case "in_progress":
		// position_seconds > 0 (not completed = 0): completed rows hold
		// position 0, so a rewatch of a watched item has completed = 1 with
		// a live resume point and belongs in Continue Watching.
		return " AND position_seconds > 0"
	case "completed":
		return " AND completed = 1"
	default:
		return ""
	}
}

// ListProgress returns paginated progress entries, filterable by status.
// Valid status values: "in_progress", "completed", "all" (or empty string for all).
func ListProgress(db *sql.DB, profileID string, status string, limit, offset int) ([]WatchProgress, error) {
	query := progressListSelect + progressStatusPredicate(status) + `
		ORDER BY updated_at DESC, media_item_id
		LIMIT ? OFFSET ?`
	return queryProgressRows(db, query, profileID, limit, offset)
}

// ListProgressItemIDs returns the media item of every visible progress row.
func ListProgressItemIDs(ctx context.Context, db *sql.DB, profileID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT media_item_id`+progressVisibleFrom, profileID)
	if err != nil {
		return nil, fmt.Errorf("listing progress item ids: %w", err)
	}
	defer rows.Close() //nolint:errcheck // rows.Err reports the failure
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning progress item id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating progress item ids: %w", err)
	}
	return ids, nil
}

// ListCompletedProgressSince returns completed rows updated after since and,
// when until is non-zero, not after until, newest first. updated_at is
// whole-second RFC 3339 UTC text, so text order is time order.
func ListCompletedProgressSince(db *sql.DB, profileID string, since, until time.Time, limit int) ([]WatchProgress, error) {
	if until.IsZero() {
		query := progressListSelect + progressStatusPredicate("completed") + `
		  AND updated_at > ?
		ORDER BY updated_at DESC
		LIMIT ?`
		return queryProgressRows(db, query, profileID, since.UTC().Format(time.RFC3339), limit)
	}
	query := progressListSelect + progressStatusPredicate("completed") + `
		  AND updated_at > ?
		  AND updated_at <= ?
		ORDER BY updated_at DESC
		LIMIT ?`
	return queryProgressRows(db, query, profileID, since.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339), limit)
}

// ListProgressPage pages by keyset over (updated_at DESC, media_item_id DESC).
// updated_at is RFC 3339 UTC text at whole-second precision, so text order is
// time order and the key string compares exactly. The comparison is spelled
// out rather than written as a row value so it does not depend on the linked
// SQLite supporting row values.
func ListProgressPage(db *sql.DB, profileID string, status string, after *userstore.ProgressKey, limit int) ([]WatchProgress, error) {
	args := []any{profileID}
	query := progressListSelect + progressStatusPredicate(status)
	if after != nil {
		query += `
		  AND (updated_at < ? OR (updated_at = ? AND media_item_id < ?))`
		args = append(args, after.UpdatedAt, after.UpdatedAt, after.MediaItemID)
	}
	args = append(args, limit)
	query += `
		ORDER BY updated_at DESC, media_item_id DESC
		LIMIT ?`
	return queryProgressRows(db, query, args...)
}

func queryProgressRows(db *sql.DB, query string, args ...any) ([]WatchProgress, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing progress: %w", err)
	}
	defer rows.Close()

	var results []WatchProgress
	for rows.Next() {
		var wp WatchProgress
		if err := rows.Scan(
			&wp.ProfileID, &wp.MediaItemID, &wp.PositionSeconds,
			&wp.DurationSeconds, &wp.Completed, &wp.UpdatedAt,
			&wp.LastFileID, &wp.LastResolution, &wp.LastHDR, &wp.LastCodecVideo, &wp.LastEditionKey, &wp.FilePositionSeconds,
		); err != nil {
			return nil, fmt.Errorf("scanning progress row: %w", err)
		}
		results = append(results, wp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating progress rows: %w", err)
	}
	return results, nil
}

// ListProgressSince returns watch_progress rows whose server cursor (synced_seq)
// exceeds cursor, in cursor order, along with the next cursor to resume from.
// Delta delivery is driven only by synced_seq, never a client clock (invariant 1).
func ListProgressSince(db *sql.DB, profileID string, cursor int64, limit int) ([]WatchProgress, int64, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := db.Query(`
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, synced_seq,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM watch_progress
		WHERE profile_id = ? AND synced_seq IS NOT NULL AND synced_seq > ?
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = watch_progress.profile_id
			  AND hhi.media_item_id = watch_progress.media_item_id
			  AND watch_progress.updated_at <= hhi.hidden_before
		  )
		ORDER BY synced_seq ASC
		LIMIT ?
	`, profileID, cursor, limit)
	if err != nil {
		return nil, cursor, fmt.Errorf("listing progress since: %w", err)
	}
	defer rows.Close()

	next := cursor
	var results []WatchProgress
	for rows.Next() {
		var wp WatchProgress
		var seq int64
		if err := rows.Scan(
			&wp.ProfileID, &wp.MediaItemID, &wp.PositionSeconds, &wp.DurationSeconds, &wp.Completed, &wp.UpdatedAt, &seq,
			&wp.LastFileID, &wp.LastResolution, &wp.LastHDR, &wp.LastCodecVideo, &wp.LastEditionKey, &wp.FilePositionSeconds,
		); err != nil {
			return nil, cursor, fmt.Errorf("scanning progress since row: %w", err)
		}
		if seq > next {
			next = seq
		}
		results = append(results, wp)
	}
	if err := rows.Err(); err != nil {
		return nil, cursor, fmt.Errorf("iterating progress since rows: %w", err)
	}
	return results, next, nil
}

func ListProgressByMediaItems(db *sql.DB, profileID string, mediaItemIDs []string) (map[string]WatchProgress, error) {
	return (watchedBatchReader{db: db}).ListProgressByMediaItems(context.Background(), profileID, mediaItemIDs)
}

func (s watchedBatchReader) ListProgressByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]WatchProgress, error) {
	result := make(map[string]WatchProgress, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}

	placeholders := make([]string, len(mediaItemIDs))
	args := make([]any, 0, len(mediaItemIDs)+1)
	args = append(args, profileID)
	for i, mediaItemID := range mediaItemIDs {
		placeholders[i] = "?"
		args = append(args, mediaItemID)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM watch_progress
		WHERE profile_id = ? AND media_item_id IN (`+strings.Join(placeholders, ",")+`)
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = watch_progress.profile_id
			  AND hhi.media_item_id = watch_progress.media_item_id
			  AND watch_progress.updated_at <= hhi.hidden_before
		  )`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing progress by media items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var wp WatchProgress
		if err := rows.Scan(
			&wp.ProfileID, &wp.MediaItemID, &wp.PositionSeconds,
			&wp.DurationSeconds, &wp.Completed, &wp.UpdatedAt,
			&wp.LastFileID, &wp.LastResolution, &wp.LastHDR, &wp.LastCodecVideo, &wp.LastEditionKey, &wp.FilePositionSeconds,
		); err != nil {
			return nil, fmt.Errorf("scanning progress row: %w", err)
		}
		result[wp.MediaItemID] = wp
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating progress rows: %w", err)
	}
	return result, nil
}

func nilIfBlank(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

// AddHistory adds a watch history entry. If the entry ID is empty, a UUID is generated.
// If WatchedAt is empty, it defaults to the current time.
func AddHistory(db *sql.DB, entry WatchHistoryEntry) error {
	if entry.ID == "" {
		entry.ID = generateUUID()
	}
	if entry.WatchedAt == "" {
		entry.WatchedAt = nowUTC()
	}
	if entry.Source == "" {
		entry.Source = userstore.WatchHistorySourceLegacy
	}
	suppressed, err := historyIsHidden(db, entry.ProfileID, entry.MediaItemID, entry.WatchedAt)
	if err != nil {
		return err
	}
	if suppressed {
		return nil
	}
	identityJSON, err := json.Marshal(entry.Identity)
	if err != nil {
		return fmt.Errorf("marshaling watch identity: %w", err)
	}
	query := `
		INSERT INTO watch_history (id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`
	_, err = db.Exec(query, entry.ID, entry.ProfileID, entry.MediaItemID,
		entry.WatchedAt, entry.DurationSeconds, entry.Completed, entry.Source, string(identityJSON))
	if err != nil {
		return fmt.Errorf("adding history entry: %w", err)
	}
	return nil
}

func AddVisibleHistory(db *sql.DB, entry WatchHistoryEntry) (WatchHistoryEntry, error) {
	return addVisibleHistory(context.Background(), db, entry)
}

func addVisibleHistory(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, entry WatchHistoryEntry) (WatchHistoryEntry, error) {
	if entry.ID == "" {
		entry.ID = generateUUID()
	}
	if entry.WatchedAt == "" {
		entry.WatchedAt = nowUTC()
	}
	if entry.Source == "" {
		entry.Source = userstore.WatchHistorySourceLegacy
	}
	identityJSON, err := json.Marshal(entry.Identity)
	if err != nil {
		return entry, fmt.Errorf("marshaling watch identity: %w", err)
	}
	if err := db.QueryRowContext(ctx, addVisibleHistorySQL,
		entry.ID, entry.ProfileID, entry.MediaItemID, entry.WatchedAt, entry.WatchedAt,
		entry.DurationSeconds, entry.Completed, entry.Source, string(identityJSON),
		entry.ProfileID, entry.MediaItemID,
	).Scan(&entry.WatchedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return entry, userstore.ErrHistoryEntryExists
		}
		return entry, fmt.Errorf("adding visible history entry: %w", err)
	}
	return entry, nil
}

func AddHistoryIfMissing(db *sql.DB, entry WatchHistoryEntry) (bool, error) {
	if entry.ID == "" {
		entry.ID = generateUUID()
	}
	if entry.WatchedAt == "" {
		entry.WatchedAt = nowUTC()
	}
	// Timestamps here are whole-second RFC 3339 text and compare as strings,
	// so a sub-second time ("…:05.5Z" sorts before "…:05Z") is cut to its
	// second. A removal's watermark is whole-second too, so an import in the
	// same second as a removal stays hidden on this store.
	if watchedAt, err := time.Parse(time.RFC3339Nano, entry.WatchedAt); err == nil {
		entry.WatchedAt = watchedAt.UTC().Format(time.RFC3339)
	}
	if entry.Source == "" {
		entry.Source = userstore.WatchHistorySourceLegacy
	}
	identityJSON, err := json.Marshal(entry.Identity)
	if err != nil {
		return false, fmt.Errorf("marshaling watch identity: %w", err)
	}
	// One SQLite write statement holds the writer lock for the visibility
	// check, duplicate check, and insert, including across pooled connections.
	// A row in the same second is the same play, except that a partial row
	// does not hide a completion, as on Postgres.
	result, err := db.Exec(`

        INSERT INTO watch_history (id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
        SELECT ?, ?, ?, ?, ?, ?, ?, ?
        WHERE NOT EXISTS (
            SELECT 1 FROM hidden_history_items
            WHERE profile_id = ? AND media_item_id = ? AND hidden_before >= ?
        ) AND NOT EXISTS (
            SELECT 1 FROM watch_history
            WHERE profile_id = ? AND media_item_id = ? AND watched_at = ?
              AND (completed OR NOT ?)
        )`,
		entry.ID, entry.ProfileID, entry.MediaItemID, entry.WatchedAt, entry.DurationSeconds, entry.Completed, entry.Source, string(identityJSON),
		entry.ProfileID, entry.MediaItemID, entry.WatchedAt, entry.ProfileID, entry.MediaItemID, entry.WatchedAt, entry.Completed)
	if err != nil {
		return false, fmt.Errorf("adding missing history: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count imported history: %w", err)
	}
	return rows > 0, nil
}

// historyListSelect lists plays from the history-listing cutoff, so a mark
// unwatched leaves them listed. A NULL removed_before predates the column and
// reads as hidden_before.
const historyListSelect = `
		SELECT h.id, h.profile_id, h.media_item_id, h.watched_at, h.duration_seconds, h.completed, h.source, h.watch_identity
		FROM watch_history h
		WHERE h.profile_id = ?
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = h.profile_id
			  AND hhi.media_item_id = h.media_item_id
			  AND h.watched_at <= COALESCE(hhi.removed_before, hhi.hidden_before)
		  )`

// ListHistory returns paginated watch history entries ordered by most recent first.
func ListHistory(db *sql.DB, profileID string, limit, offset int) ([]WatchHistoryEntry, error) {
	query := historyListSelect + `
		ORDER BY watched_at DESC
		LIMIT ? OFFSET ?
	`
	return queryHistoryRows(db, query, profileID, limit, offset)
}

// ListHistoryPage pages by keyset over (watched_at DESC, id DESC). watched_at
// is RFC 3339 UTC text at whole-second precision, so text order is time order
// and the key string compares exactly; the comparison is spelled out rather
// than written as a row value so it does not depend on the linked SQLite
// supporting row values.
func ListHistoryPage(db *sql.DB, profileID string, after *userstore.HistoryKey, limit int) ([]WatchHistoryEntry, error) {
	args := []any{profileID}
	query := historyListSelect
	if after != nil {
		query += `
		  AND (h.watched_at < ? OR (h.watched_at = ? AND h.id < ?))`
		args = append(args, after.WatchedAt, after.WatchedAt, after.ID)
	}
	args = append(args, limit)
	query += `
		ORDER BY h.watched_at DESC, h.id DESC
		LIMIT ?`
	return queryHistoryRows(db, query, args...)
}

func queryHistoryRows(db *sql.DB, query string, args ...any) ([]WatchHistoryEntry, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing history: %w", err)
	}
	defer rows.Close()

	var results []WatchHistoryEntry
	for rows.Next() {
		var entry WatchHistoryEntry
		var identityJSON string
		if err := rows.Scan(
			&entry.ID, &entry.ProfileID, &entry.MediaItemID,
			&entry.WatchedAt, &entry.DurationSeconds, &entry.Completed, &entry.Source,
			&identityJSON,
		); err != nil {
			return nil, fmt.Errorf("scanning history row: %w", err)
		}
		if identityJSON != "" && identityJSON != "{}" {
			_ = json.Unmarshal([]byte(identityJSON), &entry.Identity)
		}
		results = append(results, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating history rows: %w", err)
	}
	return results, nil
}

func ListCompletedHistory(db *sql.DB, query userstore.CompletedHistoryQuery) ([]WatchHistoryEntry, error) {
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	filters, args := completedHistoryFilterSQL(query.ProfileID, query.MediaItemIDs, query.IncludeSources, query.ExcludeSources)
	// With a media filter, idx_watch_history_item_witness finds the rows
	// directly. The unary plus (a no-op on the value) keeps SQLite from
	// picking idx_watch_history_profile_watched for the ORDER BY or the key
	// bound instead, which would walk the whole profile.
	watchedAt := "h.watched_at"
	if len(compactText(query.MediaItemIDs)) > 0 {
		watchedAt = "+h.watched_at"
	}
	// The key is the stored text, compared the way ORDER BY sorts it. The
	// leading watched_at >= ? lets idx_watch_history_profile_watched bound
	// the scan; like ListHistoryPage, this avoids row-value syntax.
	if query.After != nil {
		filters += `
		  AND ` + watchedAt + ` >= ? AND (h.watched_at > ? OR h.id > ?)`
		args = append(args, query.After.WatchedAt, query.After.WatchedAt, query.After.ID)
	}
	args = append(args, limit, query.Offset)
	rows, err := db.Query(`
		SELECT h.id, h.profile_id, h.media_item_id, h.watched_at, h.duration_seconds, h.completed, h.source, h.watch_identity
		FROM watch_history h
		WHERE h.profile_id = ?
		  AND h.completed = 1
		`+filters+completedHistoryVisibleSQL+`
		ORDER BY `+watchedAt+` ASC, h.id ASC
		LIMIT ? OFFSET ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing completed history: %w", err)
	}
	defer rows.Close()

	var results []WatchHistoryEntry
	for rows.Next() {
		var entry WatchHistoryEntry
		var identityJSON string
		if err := rows.Scan(
			&entry.ID, &entry.ProfileID, &entry.MediaItemID,
			&entry.WatchedAt, &entry.DurationSeconds, &entry.Completed, &entry.Source,
			&identityJSON,
		); err != nil {
			return nil, fmt.Errorf("scanning completed history row: %w", err)
		}
		if identityJSON != "" && identityJSON != "{}" {
			_ = json.Unmarshal([]byte(identityJSON), &entry.Identity)
		}
		results = append(results, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating completed history rows: %w", err)
	}
	return results, nil
}

func ListCompletedHistoryItems(db *sql.DB, query userstore.CompletedHistoryItemQuery) ([]userstore.CompletedHistoryItem, error) {
	filters, args := completedHistoryFilterSQL(query.ProfileID, query.MediaItemIDs, query.IncludeSources, query.ExcludeSources)
	rows, err := db.Query(`
		SELECT h.media_item_id, MAX(h.watched_at), COUNT(*)
		FROM watch_history h
		WHERE h.profile_id = ?
		  AND h.completed = 1
		`+filters+completedHistoryVisibleSQL+`
		GROUP BY h.media_item_id
		ORDER BY h.media_item_id ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing completed history items: %w", err)
	}
	defer rows.Close()

	var results []userstore.CompletedHistoryItem
	for rows.Next() {
		var item userstore.CompletedHistoryItem
		if err := rows.Scan(&item.MediaItemID, &item.WatchedAt, &item.PlayCount); err != nil {
			return nil, fmt.Errorf("scanning completed history item: %w", err)
		}
		results = append(results, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating completed history items: %w", err)
	}
	return results, nil
}

const completedHistoryVisibleSQL = `
		  AND NOT EXISTS (
			SELECT 1
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = h.profile_id
			  AND hhi.media_item_id = h.media_item_id
			  AND h.watched_at <= hhi.hidden_before
		  )`

const visibleTimestampSQL = `
			CASE
				WHEN hhi.hidden_before IS NOT NULL AND ? <= hhi.hidden_before
				THEN strftime('%Y-%m-%dT%H:%M:%SZ', hhi.hidden_before, '+1 second')
				ELSE ?
			END`

func completedHistoryFilterSQL(
	profileID string,
	mediaItemIDs []string,
	includeSources []userstore.WatchHistorySource,
	excludeSources []userstore.WatchHistorySource,
) (string, []any) {
	args := []any{profileID}
	var filters strings.Builder
	if len(includeSources) > 0 {
		placeholders := make([]string, 0, len(includeSources))
		for _, source := range includeSources {
			placeholders = append(placeholders, "?")
			args = append(args, string(source))
		}
		filters.WriteString(" AND h.source IN (" + strings.Join(placeholders, ",") + ")")
	}
	if len(excludeSources) > 0 {
		placeholders := make([]string, 0, len(excludeSources))
		for _, source := range excludeSources {
			placeholders = append(placeholders, "?")
			args = append(args, string(source))
		}
		filters.WriteString(" AND h.source NOT IN (" + strings.Join(placeholders, ",") + ")")
	}
	mediaItemIDs = compactText(mediaItemIDs)
	if len(mediaItemIDs) > 0 {
		placeholders := make([]string, 0, len(mediaItemIDs))
		for _, mediaItemID := range mediaItemIDs {
			placeholders = append(placeholders, "?")
			args = append(args, mediaItemID)
		}
		filters.WriteString(" AND h.media_item_id IN (" + strings.Join(placeholders, ",") + ")")
	}
	return filters.String(), args
}

func RemoveHistoryItems(db *sql.DB, profileID string, mediaItemIDs []string, removedAt time.Time) error {
	return inHistoryCutoffTx(db, "remove history items", func(tx *sql.Tx) error {
		return removeHistoryItems(context.Background(), tx, profileID, mediaItemIDs, removedAt)
	})
}

// ClearWatchedState marks the items unwatched without touching their history.
func ClearWatchedState(db *sql.DB, profileID string, mediaItemIDs []string, clearedAt time.Time) error {
	return inHistoryCutoffTx(db, "clear watched state", func(tx *sql.Tx) error {
		return clearWatchedState(context.Background(), tx, profileID, mediaItemIDs, clearedAt)
	})
}

func inHistoryCutoffTx(db *sql.DB, op string, fn func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin %s: %w", op, err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s: %w", op, err)
	}
	return nil
}

// removeHistoryItems raises both cutoffs, then deletes the plays at or before
// the listing cutoff and the progress rows.
func removeHistoryItems(ctx context.Context, tx *sql.Tx, profileID string, mediaItemIDs []string, removedAt time.Time) error {
	mediaItemIDs = compactText(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if err := raiseHistoryCutoffs(ctx, tx, profileID, mediaItemIDs, removedAt, true); err != nil {
		return err
	}
	ids, _ := json.Marshal(mediaItemIDs)
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM watch_history
		WHERE profile_id = ?
		  AND media_item_id IN (SELECT value FROM json_each(?))
		  AND watched_at <= (
			SELECT hhi.removed_before
			FROM hidden_history_items hhi
			WHERE hhi.profile_id = watch_history.profile_id
			  AND hhi.media_item_id = watch_history.media_item_id
		  )
	`, profileID, string(ids)); err != nil {
		return fmt.Errorf("deleting removed history rows: %w", err)
	}
	return deleteClearedProgress(ctx, tx, profileID, mediaItemIDs)
}

// clearWatchedState raises the watched-state cutoff and deletes the progress
// rows. The plays stay listed in history; at or before the cutoff they no
// longer count as watched, and an import of one is skipped.
func clearWatchedState(ctx context.Context, tx preferenceSettingsExecutor, profileID string, mediaItemIDs []string, clearedAt time.Time) error {
	mediaItemIDs = compactText(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if err := raiseHistoryCutoffs(ctx, tx, profileID, mediaItemIDs, clearedAt, false); err != nil {
		return err
	}
	return deleteClearedProgress(ctx, tx, profileID, mediaItemIDs)
}

// raiseHistoryCutoffs moves hidden_before to at, or past the newest play when
// one is dated later. A removal moves removed_before with it. An unmark keeps
// the listing cutoff: a legacy NULL becomes the old hidden_before it stood
// for, and a new row stores the empty string, which sorts before every
// timestamp.
func raiseHistoryCutoffs(ctx context.Context, tx preferenceSettingsExecutor, profileID string, mediaItemIDs []string, at time.Time, removal bool) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	atText := at.UTC().Format(time.RFC3339)
	targetValues := make([]string, len(mediaItemIDs))
	watermarkArgs := make([]any, 0, len(mediaItemIDs)+6)
	for i, mediaItemID := range mediaItemIDs {
		targetValues[i] = "(?)"
		watermarkArgs = append(watermarkArgs, mediaItemID)
	}
	watermarkArgs = append(watermarkArgs, atText, atText, profileID, profileID, removal, atText)
	if _, err := tx.ExecContext(ctx, `
		WITH target(media_item_id) AS (
			VALUES `+strings.Join(targetValues, ",")+`
		),
		watermark AS (
			SELECT
				t.media_item_id,
				CASE
					WHEN MAX(h.watched_at) IS NOT NULL AND MAX(h.watched_at) > ?
					THEN MAX(h.watched_at)
					ELSE ?
				END AS hidden_before
			FROM target t
			LEFT JOIN watch_history h
			  ON h.profile_id = ?
			 AND h.media_item_id = t.media_item_id
			GROUP BY t.media_item_id
		)
		INSERT INTO hidden_history_items (profile_id, media_item_id, hidden_before, removed_before, updated_at)
		SELECT ?, media_item_id, hidden_before, CASE WHEN ? THEN hidden_before ELSE '' END, ?
		FROM watermark
		WHERE true
		ON CONFLICT(profile_id, media_item_id) DO UPDATE SET
			hidden_before = CASE
				WHEN excluded.hidden_before > hidden_history_items.hidden_before
				THEN excluded.hidden_before
				ELSE hidden_history_items.hidden_before
			END,
			removed_before = CASE
				WHEN excluded.removed_before > COALESCE(hidden_history_items.removed_before, hidden_history_items.hidden_before)
				THEN excluded.removed_before
				ELSE COALESCE(hidden_history_items.removed_before, hidden_history_items.hidden_before)
			END,
			updated_at = excluded.updated_at
	`, watermarkArgs...); err != nil {
		return fmt.Errorf("upserting hidden history items: %w", err)
	}
	return nil
}

func deleteClearedProgress(ctx context.Context, tx preferenceSettingsExecutor, profileID string, mediaItemIDs []string) error {
	ids, _ := json.Marshal(mediaItemIDs)
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM watch_progress
		WHERE profile_id = ?
		  AND media_item_id IN (SELECT value FROM json_each(?))
	`, profileID, string(ids)); err != nil {
		return fmt.Errorf("deleting removed progress rows: %w", err)
	}
	return nil
}

func DeleteHistoryBySource(db *sql.DB, profileID string, mediaItemIDs []string, source userstore.WatchHistorySource) error {
	if len(mediaItemIDs) == 0 {
		return nil
	}
	placeholders := make([]string, len(mediaItemIDs))
	args := make([]any, 0, len(mediaItemIDs)+2)
	args = append(args, profileID, source)
	for i, mediaItemID := range mediaItemIDs {
		placeholders[i] = "?"
		args = append(args, mediaItemID)
	}
	_, err := db.Exec(
		`DELETE FROM watch_history
		WHERE profile_id = ? AND source = ? AND media_item_id IN (`+strings.Join(placeholders, ",")+`)`,
		args...,
	)
	if err != nil {
		return fmt.Errorf("deleting history by source: %w", err)
	}
	return nil
}

func historyIsHidden(db preferenceSettingsExecutor, profileID, mediaItemID, watchedAt string) (bool, error) {
	var exists bool
	if err := db.QueryRow(`
		SELECT EXISTS(
			SELECT 1
			FROM hidden_history_items
			WHERE profile_id = ?
			  AND media_item_id = ?
			  AND hidden_before >= ?
		)
	`, profileID, mediaItemID, watchedAt).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking hidden history item: %w", err)
	}
	return exists, nil
}

func VisibleHistoryTimestamps(db *sql.DB, profileID string, mediaItemIDs []string, at time.Time) (map[string]string, error) {
	mediaItemIDs = compactText(mediaItemIDs)
	result := make(map[string]string, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	targetValues := make([]string, len(mediaItemIDs))
	args := make([]any, 0, len(mediaItemIDs)+1)
	for i, mediaItemID := range mediaItemIDs {
		targetValues[i] = "(?)"
		args = append(args, mediaItemID)
	}
	args = append(args, profileID)
	rows, err := db.Query(`
		WITH target(media_item_id) AS (
			VALUES `+strings.Join(targetValues, ",")+`
		)
		SELECT t.media_item_id, hhi.hidden_before
		FROM target t
		LEFT JOIN hidden_history_items hhi
		  ON hhi.media_item_id = t.media_item_id
		 AND hhi.profile_id = ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing visible history timestamps: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var mediaItemID string
		var hiddenBefore sql.NullString
		if err := rows.Scan(&mediaItemID, &hiddenBefore); err != nil {
			return nil, fmt.Errorf("scanning visible history timestamp: %w", err)
		}
		result[mediaItemID] = visibleTimestampAfterHiddenString(at, hiddenBefore)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating visible history timestamps: %w", err)
	}
	return result, nil
}

func visibleTimestampAfterHiddenString(at time.Time, hiddenBefore sql.NullString) string {
	timestamp := at.UTC().Format(time.RFC3339)
	if !hiddenBefore.Valid {
		return timestamp
	}
	hiddenAt, err := time.Parse(time.RFC3339, hiddenBefore.String)
	if err != nil {
		return timestamp
	}
	if at.UTC().After(hiddenAt) {
		return timestamp
	}
	return hiddenAt.UTC().Add(time.Second).Format(time.RFC3339)
}

func compactText(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}
