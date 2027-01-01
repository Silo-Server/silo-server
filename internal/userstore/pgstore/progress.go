package pgstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/readtx"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func scanWatchProgress(scanner interface {
	Scan(dest ...any) error
}) (*userstore.WatchProgress, error) {
	var wp userstore.WatchProgress
	var updatedAt time.Time
	err := scanner.Scan(
		&wp.ProfileID, &wp.MediaItemID, &wp.PositionSeconds,
		&wp.DurationSeconds, &wp.Completed, &updatedAt,
		&wp.LastFileID, &wp.LastResolution, &wp.LastHDR, &wp.LastCodecVideo, &wp.LastEditionKey, &wp.FilePositionSeconds,
	)
	if err != nil {
		return nil, err
	}
	wp.UpdatedAt = timeToString(updatedAt)
	wp.UpdatedAtTime = updatedAt.UTC()
	return &wp, nil
}

func scanWatchHistoryEntry(scanner interface {
	Scan(dest ...any) error
}) (*userstore.WatchHistoryEntry, error) {
	var entry userstore.WatchHistoryEntry
	var watchedAt time.Time
	var identityJSON string
	err := scanner.Scan(
		&entry.ID, &entry.ProfileID, &entry.MediaItemID,
		&watchedAt, &entry.DurationSeconds, &entry.Completed, &entry.Source,
		&identityJSON,
	)
	if err != nil {
		return nil, err
	}
	entry.WatchedAt = timeToString(watchedAt)
	entry.WatchedAtTime = watchedAt.UTC()
	if identityJSON != "" && identityJSON != "{}" {
		_ = json.Unmarshal([]byte(identityJSON), &entry.Identity)
	}
	return &entry, nil
}

func (s *PostgresUserStore) UpdateProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	position, completed, skip := userstore.ResolveProgressState(position, duration, thresholds)
	if skip {
		return nil
	}
	_, err := s.updateProgress(ctx, lockedStatement{s, profileID}.Exec, profileID, mediaItemID, progressWrite{position: position, duration: duration, completed: completed})
	return err
}

// lockedStatement runs one statement under the profile's shared history lock,
// as the Exec or QueryRow a writer takes. The lock and the statement go in one
// batch: one implicit transaction and one round trip, with the statement
// reading the history hides committed before the lock was taken.
type lockedStatement struct {
	store     *PostgresUserStore
	profileID string
}

func (l lockedStatement) run(ctx context.Context, sql string, args []any, read func(*pgx.QueuedQuery)) error {
	batch := &pgx.Batch{}
	batch.Queue(userstore.ImportedHistorySharedLockSQL, l.store.userID, l.profileID)
	read(batch.Queue(sql, args...))
	return l.store.pool.SendBatch(ctx, batch).Close()
}

func (l lockedStatement) Exec(ctx context.Context, sql string, args ...any) (tag pgconn.CommandTag, err error) {
	err = l.run(ctx, sql, args, func(query *pgx.QueuedQuery) {
		query.Exec(func(result pgconn.CommandTag) error {
			tag = result
			return nil
		})
	})
	return tag, err
}

func (l lockedStatement) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return lockedRow(func(dest ...any) error {
		return l.run(ctx, sql, args, func(query *pgx.QueuedQuery) {
			query.QueryRow(func(row pgx.Row) error { return row.Scan(dest...) })
		})
	})
}

// lockedRow is a lockedStatement's row: Scan runs the batch.
type lockedRow func(dest ...any) error

func (r lockedRow) Scan(dest ...any) error { return r(dest...) }

// WriteSequencedPlaybackProgress holds the attempt row through the watch-state
// write. Heartbeats require a live attempt. A stop that won before expiry
// can still checkpoint its accepted sample while its finalizer runs.
func (s *PostgresUserStore) WriteSequencedPlaybackProgress(
	ctx context.Context, sample userstore.PlaybackSample, profileID, mediaItemID string,
	position, duration float64, thresholds userstore.ProgressThresholds, hints userstore.VersionHints,
) (bool, bool, error) {
	raw := position
	position, completed, skip := userstore.ResolveProgressState(position, duration, thresholds)
	if skip || sample.Holds(raw, completed) {
		return false, false, s.checkLatestSample(ctx, sample, profileID)
	}
	write := progressWrite{position: position, duration: duration, completed: completed, sample: &sample, late: sample.Paused, hints: &hints}
	// A write that passes a hold also releases it, so it takes the longer way.
	if !completed && sample.HoldUntil == 0 {
		written, err := s.writeHeartbeat(ctx, profileID, mediaItemID, write)
		return written, false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Before the attempt row: a write waiting here holds up no newer sample.
	if err := userstore.LockImportedHistoryShared(ctx, tx, s.userID, profileID); err != nil {
		return false, false, err
	}
	var current bool
	err = tx.QueryRow(ctx, lockSampleAttemptSQL, s.lockSampleAttemptArgs(sample, profileID)...).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, userstore.ErrPlaybackSampleNotLatest
	}
	if err != nil {
		return false, false, err
	}
	var wasCompleted bool
	if completed {
		if wasCompleted, err = s.progressCompleted(ctx, tx, profileID, mediaItemID); err != nil {
			return false, false, err
		}
	}
	written, err := s.updateProgress(ctx, tx.Exec, profileID, mediaItemID, write)
	if err != nil || (!written && !completed) {
		return false, false, err
	}
	if !written {
		if changed, err := s.completePlaybackSample(ctx, tx, profileID, mediaItemID, sample); err != nil || !changed {
			return false, false, err
		}
	}
	if sample.HoldUntil > 0 {
		// The play passed the point it protected. A stop waits for the attempt
		// row, so it finds the hold gone.
		if _, err := tx.Exec(ctx, `
			UPDATE playback_v3_attempts SET normalized_request = normalized_request #- '{multipart_start,hold_until_seconds}'
			WHERE session_id = $1::uuid`, sample.SessionID); err != nil {
			return false, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, err
	}
	return true, completed && !wasCompleted, nil
}

func (s *PostgresUserStore) progressCompleted(ctx context.Context, tx pgx.Tx, profileID, mediaItemID string) (completed bool, err error) {
	err = tx.QueryRow(ctx, `
		SELECT completed FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		s.userID, profileID, mediaItemID).Scan(&completed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return completed, err
}

func (s *PostgresUserStore) WritePlaybackReport(ctx context.Context, report userstore.PlaybackReport) (bool, error) {
	position, completed, skip := userstore.ResolveProgressState(report.Position, report.Duration, report.Thresholds)
	if skip {
		return false, nil
	}
	sample := report.Session
	ordered := (report.Stop || report.Paused) && !sample.AcceptedAt.IsZero()
	if !ordered {
		sample.AcceptedAt = time.Time{}
	}
	write := progressWrite{
		position: position, duration: report.Duration, completed: completed,
		sample: &sample, always: !ordered, stop: ordered, late: report.Paused && !report.Stop, hints: report.Hints,
	}
	if !completed {
		_, err := s.updateProgress(ctx, lockedStatement{s, report.ProfileID}.Exec, report.ProfileID, report.MediaItemID, write)
		return false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := userstore.LockImportedHistoryShared(ctx, tx, s.userID, report.ProfileID); err != nil {
		return false, err
	}
	wasCompleted, err := s.progressCompleted(ctx, tx, report.ProfileID, report.MediaItemID)
	if err != nil {
		return false, err
	}
	written, err := s.updateProgress(ctx, tx.Exec, report.ProfileID, report.MediaItemID, write)
	if err != nil {
		return false, err
	}
	if !written {
		if written, err = s.completePlaybackSample(ctx, tx, report.ProfileID, report.MediaItemID, sample); err != nil {
			return false, err
		}
	}
	return written && !wasCompleted, tx.Commit(ctx)
}

// latestSampleSQL finds the attempt while the sample is still its latest and
// may be saved. lockSampleAttemptSQL also locks it.
var (
	latestSampleSQL = `
		SELECT TRUE FROM playback_v3_attempts a
		WHERE session_id = $1::uuid AND last_sequence = $2 AND user_id = $3 AND profile_id = $4
		  AND ` + sampleMaySaveSQL("$5::text", "$6::timestamptz")
	lockSampleAttemptSQL = latestSampleSQL + `
		FOR UPDATE`
)

// checkLatestSample is for a sample that saves nothing: its caller still has to
// know whether a newer one replaced it.
func (s *PostgresUserStore) checkLatestSample(ctx context.Context, sample userstore.PlaybackSample, profileID string) error {
	var latest bool
	err := s.pool.QueryRow(ctx, latestSampleSQL, s.lockSampleAttemptArgs(sample, profileID)...).Scan(&latest)
	if errors.Is(err, pgx.ErrNoRows) {
		return userstore.ErrPlaybackSampleNotLatest
	}
	return err
}

func (s *PostgresUserStore) lockSampleAttemptArgs(sample userstore.PlaybackSample, profileID string) []any {
	return []any{sample.SessionID, sample.Sequence, s.userID, profileID, sample.StopID, sample.AcceptedAt}
}

// sampleMaySaveSQL is true for attempt a while it is live, or stopped by the
// sample's own stop. When several screens play together, only the one that
// saves for them may write.
func sampleMaySaveSQL(stopID, acceptedAt string) string {
	return `((` + stopID + ` = '' AND stopped_at IS NULL AND expires_at > NOW())
		       OR (` + stopID + ` <> '' AND stopped_at IS NOT NULL AND stop_id::text = ` + stopID + `))
		  AND NOT EXISTS (
		    SELECT FROM playback_remote_history h
		    WHERE h.user_id=a.user_id AND h.profile_id=a.profile_id AND h.playback_attempt_id=a.playback_attempt_id
		      AND (h.writer_since > ` + acceptedAt + ` OR
		           (h.role NOT IN ('writer','yield','finishing') AND NOT (h.role='yielded' AND ` + stopID + ` <> '')))
		  )`
}

// writeHeartbeat writes a resume point and its file hints in one round trip:
// the batch is one implicit transaction. The first statement takes the
// profile's shared history lock, before the attempt's row: a heartbeat waiting
// there holds up no newer sample, replan or stop of its session. The second
// waits for the attempt's lock, so the third reads the history hides committed
// before the locks were taken; the third takes the attempt's lock again
// itself, so it never writes without it.
func (s *PostgresUserStore) writeHeartbeat(ctx context.Context, profileID, mediaItemID string, write progressWrite) (written bool, err error) {
	sample := write.sample
	batch := &pgx.Batch{}
	latest := false
	batch.Queue(userstore.ImportedHistorySharedLockSQL, s.userID, profileID)
	batch.Queue(lockSampleAttemptSQL, s.lockSampleAttemptArgs(*sample, profileID)...).Exec(func(tag pgconn.CommandTag) error {
		latest = tag.RowsAffected() > 0
		return nil
	})
	args := append(s.updateProgressArgs(profileID, mediaItemID, write), sample.Sequence, sample.StopID)
	batch.Queue(heartbeatSQL, args...).Exec(func(tag pgconn.CommandTag) error {
		written = tag.RowsAffected() > 0
		return nil
	})
	if err := s.pool.SendBatch(ctx, batch).Close(); err != nil {
		return false, fmt.Errorf("writing playback heartbeat: %w", err)
	}
	if !latest {
		return false, userstore.ErrPlaybackSampleNotLatest
	}
	return written, nil
}

// OrdersPlaybackSamples implements userstore.PlaybackSampleOrderer.
func (s *PostgresUserStore) OrdersPlaybackSamples() bool { return true }

// CommitPlaybackStop commits the replay marker alongside the history and
// progress. History can be removed before the stop's receipt is finalized.
func (s *PostgresUserStore) CommitPlaybackStop(ctx context.Context, stop userstore.PlaybackStopWrite) ([]userstore.WatchHistoryEntry, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	entry := stop.Entry
	marker, err := tx.Exec(ctx, `
		INSERT INTO playback_stop_commits (user_id, profile_id, id, expires_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id, id) DO NOTHING`,
		s.userID, entry.ProfileID, entry.ID, stop.ReplayUntil)
	if err != nil {
		return nil, false, err
	}
	if marker.RowsAffected() == 0 {
		return nil, true, nil
	}
	// After the marker, which locks the profile row: a profile delete takes
	// that row before this lock, and the other order would deadlock with it.
	// Before the expired markers, which span the account's profiles.
	if err := userstore.LockImportedHistoryShared(ctx, tx, s.userID, entry.ProfileID); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM playback_stop_commits WHERE user_id = $1 AND expires_at <= NOW()`, s.userID); err != nil {
		return nil, false, err
	}
	if _, err := s.addVisibleHistory(ctx, tx, entry); errors.Is(err, userstore.ErrHistoryEntryExists) {
		return nil, true, tx.Commit(ctx)
	} else if err != nil {
		return nil, false, err
	}
	if err := s.commitStopProgress(ctx, tx, stop); err != nil {
		return nil, false, err
	}
	order, explicit := stop.Order()
	spanned, err := s.markWatchedBatchTx(ctx, tx, entry.ProfileID, stop.SpannedTargets, stop.SpannedHistory, order, explicit)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return spanned, false, nil
}

func (s *PostgresUserStore) commitStopProgress(ctx context.Context, tx pgx.Tx, stop userstore.PlaybackStopWrite) error {
	sample, explicit := stop.Order()
	if sample != nil && !explicit && sample.Sequence == 0 {
		return nil
	}
	entry := stop.Entry
	position, completed, _ := userstore.ResolveProgressState(stop.PositionSeconds, entry.DurationSeconds, stop.Thresholds)
	if sample.Holds(stop.PositionSeconds, completed) {
		return nil
	}
	written, err := s.updateProgress(ctx, tx.Exec, entry.ProfileID, entry.MediaItemID, progressWrite{
		position: position, duration: entry.DurationSeconds, completed: completed, sample: sample, stop: explicit, late: !explicit, hints: &stop.Hints,
	})
	if err != nil || written || !completed || sample == nil {
		return err
	}
	_, err = s.completePlaybackSample(ctx, tx, entry.ProfileID, entry.MediaItemID, *sample)
	return err
}

// Credits or thresholds can change after the heartbeat. Clear its own
// position on completion, but keep a later play's resume point and hints.
func (s *PostgresUserStore) completePlaybackSample(ctx context.Context, tx pgx.Tx, profileID, mediaItemID string, sample userstore.PlaybackSample) (bool, error) {
	at := sample.AcceptedAt
	if at.IsZero() {
		at = time.Unix(0, 0)
	}
	tag, err := tx.Exec(ctx, `UPDATE user_watch_progress
		SET completed = TRUE, position_seconds = CASE
			WHEN resume_session_id = $4 AND resume_at = $5 THEN 0 ELSE position_seconds END,
			last_file_position_seconds = CASE
			WHEN resume_session_id = $4 AND resume_at = $5 THEN NULL ELSE last_file_position_seconds END
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
		  AND (NOT completed OR (resume_session_id = $4 AND resume_at = $5 AND position_seconds > 0))`,
		s.userID, profileID, mediaItemID, sample.SessionID, at)
	return tag.RowsAffected() > 0, err
}

// progressWrite is one write of an item's resume point.
type progressWrite struct {
	position, duration float64
	completed          bool
	// sample is the playback sample the position came from. Nil is a change a
	// person made or a sync write, which always applies.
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
	// hints name the file that played. Nil keeps the stored ones.
	hints *userstore.VersionHints
}

// updateProgress orders heartbeats and expiry recovery by acceptance time.
// Explicit writes use the database clock. Only updated_at is raised to keep
// a play visible after a history reset.
func (s *PostgresUserStore) updateProgress(ctx context.Context, exec func(context.Context, string, ...any) (pgconn.CommandTag, error), profileID, mediaItemID string, write progressWrite) (bool, error) {
	tag, err := exec(ctx, updateProgressSQL, s.updateProgressArgs(profileID, mediaItemID, write)...)
	if err != nil {
		return false, fmt.Errorf("updating progress: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// updateProgressArgs are the parameters progressUpsertSQL numbers $1 to $18.
func (s *PostgresUserStore) updateProgressArgs(profileID, mediaItemID string, write progressWrite) []any {
	var acceptedAt *time.Time
	var sessionID string
	if write.sample != nil {
		sessionID = write.sample.SessionID
		if !write.sample.AcceptedAt.IsZero() {
			acceptedAt = &write.sample.AcceptedAt
		}
	}
	var fileID *int
	var resolution, codec, edition *string
	var hdr *bool
	var filePosition *float64
	if hints := write.hints; hints != nil {
		fileID, resolution, hdr, codec, edition = &hints.FileID, &hints.Resolution, &hints.HDR, &hints.CodecVideo, nilIfEmpty(hints.EditionKey)
		if !write.completed {
			filePosition = hints.FilePositionSeconds
		}
	}
	return []any{
		s.userID, profileID, mediaItemID, write.position, write.duration, write.completed, acceptedAt, sessionID, write.sample == nil || write.always, write.stop,
		write.hints != nil, fileID, resolution, hdr, codec, edition, filePosition, write.late,
	}
}

var updateProgressSQL = progressUpsertSQL("")

// heartbeatSQL is updateProgressSQL for a playback sample: it writes only
// while the sample at sequence $19, from stop $20 if any, may be saved.
var heartbeatSQL = progressUpsertSQL(`
		CROSS JOIN (
			SELECT 1 FROM playback_v3_attempts a
			WHERE session_id = $8::text::uuid AND last_sequence = $19 AND user_id = $1 AND profile_id = $2
			  AND ` + sampleMaySaveSQL("$20::text", "COALESCE($7::timestamptz, 'epoch')") + `
			FOR UPDATE
		) attempt`)

// progressUpsertSQL is the resume-point write. guard joins a condition on it.
//
// `completed` is a one-way watched latch; position resets to 0 on
// completion so `position_seconds > 0` means "has a resume point".
// Position itself is last-write-wins: a deliberate backward seek is a
// legitimate resume point (the old GREATEST clamp made "rewind and stop"
// resume at the stale, later position on every client). Rewatching a
// completed row still re-enters Continue Watching (stored position is 0,
// any heartbeat replaces it) while the watched flag survives.
//
// A stop keeps its place in the order: resume_at is when its session last
// played, not when the stop arrived. The added microsecond keeps it apart
// from that session's own last heartbeat, because a tie looks like an
// unstamped write to clear_replaced_resume_sample.
func progressUpsertSQL(guard string) string {
	return `
		WITH visible AS (
			SELECT seed.written_at, hhi.hidden_before,
				CASE
					WHEN hhi.hidden_before IS NOT NULL AND seed.written_at <= hhi.hidden_before
					THEN hhi.hidden_before + interval '1 second'
					ELSE seed.written_at
				END AS updated_at
			FROM (SELECT COALESCE(CASE WHEN NOT $10 THEN $7::timestamptz END, clock_timestamp()) AS written_at) seed
			LEFT JOIN user_history_hidden_items hhi
			  ON hhi.user_id = $1
			 AND hhi.profile_id = $2
			 AND hhi.media_item_id = $3
		)
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, resume_at, resume_session_id,
			last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds)
		-- An unstamped sample predates stamped samples, even when recovered last.
		SELECT $1, $2, $3, $4, $5, $6, updated_at,
		       CASE WHEN $10 THEN $7 + interval '1 microsecond' WHEN $9 THEN written_at ELSE COALESCE($7, 'epoch'::timestamptz) END, NULLIF($8::text, ''),
		       $12::int, $13::text, $14::boolean, $15::text, $16::text, $17::double precision
		FROM visible` + guard + `
		-- A restored cutoff can lie ahead of the clock. It says nothing about
		-- what the viewer did since the sample.
		WHERE NOT ($18 AND COALESCE(hidden_before > $7::timestamptz AND hidden_before <= clock_timestamp(), FALSE)
		           AND NOT EXISTS (SELECT 1 FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3))
		ON CONFLICT(user_id, profile_id, media_item_id) DO UPDATE SET
			position_seconds = CASE WHEN excluded.completed THEN 0
				ELSE excluded.position_seconds END,
			duration_seconds = excluded.duration_seconds,
			completed = CASE WHEN excluded.completed
				THEN TRUE ELSE user_watch_progress.completed END,
			resume_at = CASE
				WHEN $10 AND user_watch_progress.resume_session_id = excluded.resume_session_id
				THEN GREATEST(excluded.resume_at, user_watch_progress.resume_at + interval '1 microsecond')
				WHEN $9 THEN clock_timestamp() ELSE excluded.resume_at END,
			resume_session_id = excluded.resume_session_id,
			updated_at = excluded.updated_at,
			event_at = excluded.updated_at,
			last_file_id = CASE WHEN $11 THEN excluded.last_file_id ELSE user_watch_progress.last_file_id END,
			last_resolution = CASE WHEN $11 THEN excluded.last_resolution ELSE user_watch_progress.last_resolution END,
			last_hdr = CASE WHEN $11 THEN excluded.last_hdr ELSE user_watch_progress.last_hdr END,
			last_codec_video = CASE WHEN $11 THEN excluded.last_codec_video ELSE user_watch_progress.last_codec_video END,
			last_edition_key = CASE WHEN $11 THEN excluded.last_edition_key ELSE user_watch_progress.last_edition_key END,
			last_file_position_seconds = excluded.last_file_position_seconds
		WHERE $9
		   OR ($10 AND NOT (COALESCE(user_watch_progress.resume_session_id <> $8::text, $18::boolean) AND COALESCE(user_watch_progress.resume_at, user_watch_progress.updated_at) > $7::timestamptz))
		   OR (NOT $10 AND COALESCE(user_watch_progress.resume_at, user_watch_progress.updated_at) < $7::timestamptz)`
}

// SetProgress accepts backward seeks just as UpdateProgress does.
func (s *PostgresUserStore) SetProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	return s.UpdateProgress(ctx, profileID, mediaItemID, position, duration, thresholds)
}

func (s *PostgresUserStore) SetProgressAt(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) error {
	if position < 0 {
		position = 0
	}
	if duration < 0 {
		duration = 0
	}
	if completed {
		position = 0
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	suppressed, err := s.historyIsHidden(ctx, profileID, mediaItemID, updatedAt.UTC())
	if err != nil {
		return err
	}
	if suppressed {
		return nil
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, resume_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, LEAST($7::timestamptz, clock_timestamp()))
		ON CONFLICT(user_id, profile_id, media_item_id) DO UPDATE SET
			position_seconds = excluded.position_seconds,
			duration_seconds = excluded.duration_seconds,
			completed = user_watch_progress.completed OR excluded.completed,
			updated_at = excluded.updated_at,
			event_at = excluded.updated_at,
			resume_at = LEAST(excluded.updated_at, clock_timestamp()), resume_session_id = NULL, last_file_position_seconds = NULL`,
		s.userID, profileID, mediaItemID, position, duration, completed, updatedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("setting progress at time: %w", err)
	}
	return nil
}

func (s *PostgresUserStore) SetProgressIfNewer(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) (bool, error) {
	if position < 0 {
		position = 0
	}
	if duration < 0 {
		duration = 0
	}
	if completed {
		position = 0
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	// The write checks the removal watermark itself (historyIsHidden's test).
	// event_at is the LWW comparison key (the clamped client event time); the
	// synced_seq cursor is stamped server-side by the user_watch_progress trigger.
	// A fast device must not put the resume point ahead of the next live seek.
	tag, err := lockedStatement{s, profileID}.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, event_at, resume_at)
		SELECT $1::integer, $2::text, $3::text, $4::double precision, $5::double precision, $6::boolean,
			$7::timestamptz, $7::timestamptz, LEAST($7::timestamptz, clock_timestamp())
		WHERE NOT EXISTS (
			SELECT 1 FROM user_history_hidden_items hhi
			WHERE hhi.user_id = $1 AND hhi.profile_id = $2 AND hhi.media_item_id = $3
			  AND hhi.hidden_before >= $7::timestamptz)
		ON CONFLICT(user_id, profile_id, media_item_id) DO UPDATE SET
				position_seconds = EXCLUDED.position_seconds,
				duration_seconds = EXCLUDED.duration_seconds,
				completed = user_watch_progress.completed OR EXCLUDED.completed,
				updated_at = EXCLUDED.updated_at,
				event_at = EXCLUDED.event_at,
				resume_at = LEAST(EXCLUDED.event_at, clock_timestamp()), resume_session_id = NULL, last_file_position_seconds = NULL
			WHERE EXCLUDED.event_at > user_watch_progress.event_at`,
		s.userID, profileID, mediaItemID, position, duration, completed, updatedAt.UTC(),
	)
	if err != nil {
		return false, fmt.Errorf("setting newer progress: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// LatchCompletion checks the cutoff in the update itself, so a mark unwatched
// that commits after SetProgressIfNewer's own check still wins. Leaving
// updated_at alone keeps event_at and the resume sample; the stamp trigger
// advances synced_seq.
//
// Audiobooks are left out: Audiobookshelf clients mark a book unfinished, and
// relisten to one, by clearing completed without raising a cutoff, so an older
// completion can't be told from one the listener has undone.
//
// So are movies and episodes split into parts: a sync event carries a position
// inside one file without naming it, so an older completion can be the end of
// part one while the newer progress is in part two. A position inside a part
// says so by itself, also once a scan has left only one part.
func (s *PostgresUserStore) LatchCompletion(ctx context.Context, profileID, mediaItemID string, completedAt time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE user_watch_progress
		SET completed = TRUE
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
		  AND NOT completed
		  AND last_file_position_seconds IS NULL
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = $1
			  AND hhi.profile_id = $2
			  AND hhi.media_item_id = $3
			  AND hhi.hidden_before >= $4::timestamptz
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM media_items mi
			WHERE mi.content_id = $3 AND mi.type = 'audiobook'
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM media_files mf
			WHERE (mf.content_id = $3 OR mf.episode_id = $3)
			  AND mf.presentation_part_total > 1
		  )`,
		s.userID, profileID, mediaItemID, completedAt.UTC(),
	)
	if err != nil {
		return false, fmt.Errorf("latching completion: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListProgressSince returns user_watch_progress rows whose server cursor
// (synced_seq) exceeds cursor, in cursor order, with the next cursor to resume
// from. Delta delivery is driven only by synced_seq, never a client clock.
func (s *PostgresUserStore) ListProgressSince(ctx context.Context, profileID, cursor string) ([]userstore.WatchProgress, string, error) {
	c, _ := strconv.ParseInt(cursor, 10, 64) // empty/invalid cursor → 0 (full delta)
	const limit = 500
	rows, err := s.pool.Query(ctx, `
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, synced_seq,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND synced_seq IS NOT NULL AND synced_seq > $3
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = user_watch_progress.user_id
			  AND hhi.profile_id = user_watch_progress.profile_id
			  AND hhi.media_item_id = user_watch_progress.media_item_id
			  AND user_watch_progress.updated_at <= hhi.hidden_before
		  )
		ORDER BY synced_seq ASC
		LIMIT $4`,
		s.userID, profileID, c, limit,
	)
	if err != nil {
		return nil, cursor, fmt.Errorf("listing progress since: %w", err)
	}
	defer rows.Close()

	next := c
	var results []userstore.WatchProgress
	for rows.Next() {
		var wp userstore.WatchProgress
		var updatedAt time.Time
		var seq int64
		if err := rows.Scan(
			&wp.ProfileID, &wp.MediaItemID, &wp.PositionSeconds, &wp.DurationSeconds, &wp.Completed, &updatedAt, &seq,
			&wp.LastFileID, &wp.LastResolution, &wp.LastHDR, &wp.LastCodecVideo, &wp.LastEditionKey, &wp.FilePositionSeconds,
		); err != nil {
			return nil, cursor, fmt.Errorf("scanning progress since row: %w", err)
		}
		wp.UpdatedAt = timeToString(updatedAt)
		if seq > next {
			next = seq
		}
		results = append(results, wp)
	}
	if err := rows.Err(); err != nil {
		return nil, cursor, fmt.Errorf("iterating progress since rows: %w", err)
	}
	return results, strconv.FormatInt(next, 10), nil
}

func (s *PostgresUserStore) MarkWatched(ctx context.Context, profileID, mediaItemID string, duration float64) error {
	if duration < 0 {
		duration = 0
	}

	_, err := s.updateProgress(ctx, lockedStatement{s, profileID}.Exec, profileID, mediaItemID, progressWrite{duration: duration, completed: true})
	return err
}

func (s *PostgresUserStore) ClearProgress(ctx context.Context, profileID, mediaItemID string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3`,
		s.userID, profileID, mediaItemID,
	)
	if err != nil {
		return fmt.Errorf("clearing progress: %w", err)
	}
	return nil
}

// ClearResumePosition is one conditional UPDATE, so there is no window for a
// concurrent unmark between reading and writing the row. updated_at is raised
// to at least event_at: the stamp trigger copies updated_at into an unchanged
// event_at, and an offline write may have left event_at slightly ahead.
func (s *PostgresUserStore) ClearResumePosition(ctx context.Context, profileID, mediaItemID string, at time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		WITH locked AS (
			SELECT 1 FROM user_watch_progress
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
			FOR NO KEY UPDATE
		)
		UPDATE user_watch_progress
		SET position_seconds = 0,
			-- A tie looks like an unstamped write to clear_replaced_resume_sample.
			resume_at = GREATEST(resume_at + interval '1 microsecond', clock_timestamp()),
			resume_session_id = NULL,
			last_file_position_seconds = NULL,
			updated_at = GREATEST($4::timestamptz, updated_at, event_at),
			event_at = GREATEST($4::timestamptz, event_at)
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
		  AND EXISTS (SELECT 1 FROM locked)
		  AND position_seconds > 0
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = user_watch_progress.user_id
			  AND hhi.profile_id = user_watch_progress.profile_id
			  AND hhi.media_item_id = user_watch_progress.media_item_id
			  AND user_watch_progress.updated_at <= hhi.hidden_before
		  )`,
		s.userID, profileID, mediaItemID, at.UTC(),
	)
	if err != nil {
		return false, fmt.Errorf("clearing resume position: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// MarkWatchedBatch atomically marks incomplete targets watched and inserts
// their history rows. Conflict updates recheck completed state after any
// concurrent writer, and only changed targets emit history and provider entries.
// A series mark either lands whole or not at all. The
// prior per-episode loop committed each episode separately, which left a large
// series half-marked whenever the client disconnected mid-request.
//
// Two statements rather than a reuse of MarkProgressBatch: that one hardcodes
// duration_seconds = 0, and the manual mark-watched path must preserve each
// episode's real duration. Both statements carry the same
// user_history_hidden_items watermark logic as their single-row counterparts
// (MarkWatched, AddVisibleHistory) so a mark after a history removal stays
// visible.
func (s *PostgresUserStore) MarkWatchedBatch(
	ctx context.Context,
	profileID string,
	targets []userstore.MarkWatchedTarget,
	entries []userstore.WatchHistoryEntry,
) ([]userstore.WatchHistoryEntry, error) {
	hasTarget := false
	for _, target := range targets {
		if strings.TrimSpace(target.MediaItemID) != "" {
			hasTarget = true
			break
		}
	}
	if !hasTarget {
		return nil, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin mark watched batch: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := userstore.LockImportedHistoryShared(ctx, tx, s.userID, profileID); err != nil {
		return nil, err
	}
	written, err := s.markWatchedBatchTx(ctx, tx, profileID, targets, entries, nil, false)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit mark watched batch: %w", err)
	}
	return written, nil
}

func (s *PostgresUserStore) markWatchedBatchTx(ctx context.Context, tx pgx.Tx, profileID string, targets []userstore.MarkWatchedTarget, entries []userstore.WatchHistoryEntry, order *userstore.PlaybackSample, explicitStop bool) ([]userstore.WatchHistoryEntry, error) {
	if len(targets) == 0 {
		return nil, nil
	}

	mediaItemIDs := make([]string, 0, len(targets))
	durations := make([]float64, 0, len(targets))
	eventDates := make([]*time.Time, 0, len(targets))
	rewatchIDs := make([]string, 0)
	explicitDates := false
	seen := make(map[string]struct{}, len(targets))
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
		mediaItemIDs = append(mediaItemIDs, mediaItemID)
		durations = append(durations, duration)
		eventDates = append(eventDates, target.EventAt)
		explicitDates = explicitDates || target.EventAt != nil
		if target.RecordRewatch {
			rewatchIDs = append(rewatchIDs, mediaItemID)
		}
	}
	if len(mediaItemIDs) == 0 {
		return nil, nil
	}

	if explicitDates {
		if _, err := tx.Exec(ctx, "SELECT set_config('silo.explicit_progress_event_time', 'on', true)"); err != nil {
			return nil, fmt.Errorf("set explicit batch progress dates: %w", err)
		}
	}

	marked, err := s.markBatchProgress(ctx, tx, profileID, mediaItemIDs, durations, eventDates, rewatchIDs, order, explicitStop)
	if err != nil {
		return nil, err
	}
	return s.addMarkedHistory(ctx, tx, profileID, entries, marked)
}

// markBatchProgress marks the targets watched. order places a play's end among
// other writes, as in updateProgress; nil always applies.
func (s *PostgresUserStore) markBatchProgress(ctx context.Context, tx pgx.Tx, profileID string, mediaItemIDs []string, durations []float64, eventDates []*time.Time, rewatchIDs []string, order *userstore.PlaybackSample, explicitStop bool) ([]string, error) {
	var acceptedAt *time.Time
	var sessionID string
	if order != nil {
		sessionID = order.SessionID
		if !order.AcceptedAt.IsZero() {
			acceptedAt = &order.AcceptedAt
		}
	}
	markedRows, err := tx.Query(ctx, `
		WITH target(media_item_id, duration_seconds, event_at) AS (
			SELECT * FROM unnest($3::text[], $4::double precision[], $5::timestamptz[])
		),
		visible AS (
			SELECT
				t.media_item_id,
				t.duration_seconds,
				t.event_at,
				hhi.hidden_before,
				CASE
					WHEN hhi.hidden_before IS NOT NULL AND seed.written_at <= hhi.hidden_before
					THEN hhi.hidden_before + interval '1 second'
					ELSE seed.written_at
				END AS updated_at
			FROM target t
			CROSS JOIN (SELECT COALESCE(CASE WHEN NOT $9 THEN $7::timestamptz END, statement_timestamp()) AS written_at) seed
			LEFT JOIN user_history_hidden_items hhi
			  ON hhi.user_id = $1
			 AND hhi.profile_id = $2
			 AND hhi.media_item_id = t.media_item_id
		)
		INSERT INTO user_watch_progress
			(user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at, event_at, resume_at)
		SELECT $1, $2, media_item_id, 0, duration_seconds, TRUE, updated_at, COALESCE(event_at, updated_at),
		       CASE WHEN $8 OR $9 THEN clock_timestamp() ELSE COALESCE($7, 'epoch'::timestamptz) END
		FROM visible v
		-- As in updateProgress, an expiry can't bring back a row the viewer cleared.
		WHERE $8 OR $9 OR NOT (COALESCE(hidden_before > $7::timestamptz AND hidden_before <= clock_timestamp(), FALSE)
		           AND NOT EXISTS (SELECT 1 FROM user_watch_progress p WHERE p.user_id = $1 AND p.profile_id = $2 AND p.media_item_id = v.media_item_id))
 ORDER BY media_item_id
		ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET
			position_seconds = 0,
			-- Keep a known duration when the caller has none: jellycompat's
			-- series mark-played passes 0 for every target, and its previous
			-- MarkProgressBatch path left duration_seconds untouched.
			duration_seconds = CASE
				WHEN EXCLUDED.duration_seconds > 0 THEN EXCLUDED.duration_seconds
				ELSE user_watch_progress.duration_seconds
			END,
			completed = TRUE,
			-- A batch can wait on an earlier episode while this one receives progress.
			resume_at = CASE WHEN $8 OR $9 THEN clock_timestamp() ELSE EXCLUDED.resume_at END,
			resume_session_id = NULL,
			last_file_position_seconds = NULL,
			updated_at = EXCLUDED.updated_at,
			event_at = EXCLUDED.event_at
 WHERE ($8
  OR ($9 AND NOT (COALESCE(user_watch_progress.resume_session_id <> $10::text, FALSE) AND user_watch_progress.resume_at > $7::timestamptz))
  OR (NOT $9 AND COALESCE(user_watch_progress.resume_at, user_watch_progress.updated_at) < $7::timestamptz))
 AND (NOT user_watch_progress.completed
  OR (user_watch_progress.position_seconds > 0 AND user_watch_progress.media_item_id = ANY($6::text[]))
  OR EXISTS (
  SELECT 1 FROM user_history_hidden_items hhi
  WHERE hhi.user_id = user_watch_progress.user_id AND hhi.profile_id = user_watch_progress.profile_id
  AND hhi.media_item_id = user_watch_progress.media_item_id AND user_watch_progress.updated_at <= hhi.hidden_before
 ))
 RETURNING media_item_id`,
		s.userID, profileID, mediaItemIDs, durations, eventDates, rewatchIDs, acceptedAt, order == nil, explicitStop, sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("marking watched batch: %w", err)
	}
	marked, err := pgx.CollectRows(markedRows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading marked targets: %w", err)
	}
	// The upsert locked every target. Finish any episode whose newer
	// position won without moving its date, position or file hints.
	if order != nil && len(marked) < len(mediaItemIDs) {
		rows, err := tx.Query(ctx, `UPDATE user_watch_progress SET completed = TRUE
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[]) AND NOT completed
			RETURNING media_item_id`, s.userID, profileID, mediaItemIDs)
		if err != nil {
			return nil, err
		}
		marked, err = pgx.AppendRows(marked, rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
	}

	return marked, nil
}

const insertMarkedHistorySQL = `
			WITH entry(id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity, ord) AS (
				SELECT * FROM unnest(
					$3::text[], $4::text[], $5::timestamptz[], $6::double precision[],
					$7::boolean[], $8::text[], $9::jsonb[]
				) WITH ORDINALITY
			)
			INSERT INTO user_watch_history
				(id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
			SELECT
				e.id, $1, $2, e.media_item_id,
				CASE
					WHEN hhi.hidden_before IS NOT NULL AND e.watched_at <= hhi.hidden_before
					THEN hhi.hidden_before + interval '1 second'
					ELSE e.watched_at
				END,
				e.duration_seconds, e.completed, e.source, e.watch_identity
			FROM entry e
			LEFT JOIN user_history_hidden_items hhi
			  ON hhi.user_id = $1
			 AND hhi.profile_id = $2
			 AND hhi.media_item_id = e.media_item_id
			WHERE e.media_item_id = ANY($10::text[])
			ORDER BY e.ord
			RETURNING id, media_item_id, watched_at`

func (s *PostgresUserStore) addMarkedHistory(ctx context.Context, tx pgx.Tx, profileID string, entries []userstore.WatchHistoryEntry, marked []string) ([]userstore.WatchHistoryEntry, error) {
	now := time.Now().UTC()

	historyIDs := make([]string, 0, len(entries))
	historyItemIDs := make([]string, 0, len(entries))
	historyWatchedAt := make([]time.Time, 0, len(entries))
	historyDurations := make([]float64, 0, len(entries))
	historyCompleted := make([]bool, 0, len(entries))
	historySources := make([]string, 0, len(entries))
	historyIdentities := make([]string, 0, len(entries))
	// Entries with a blank media ID are dropped, so keep an explicit map back
	// to the caller's slice rather than assuming positional alignment.
	historySourceIndex := make([]int, 0, len(entries))
	for entryIndex, entry := range entries {
		mediaItemID := strings.TrimSpace(entry.MediaItemID)
		if mediaItemID == "" {
			continue
		}
		id := entry.ID
		if id == "" {
			id = generateUUID()
		}
		watchedAt := now
		if entry.WatchedAt != "" {
			parsed, err := time.Parse(time.RFC3339, entry.WatchedAt)
			if err != nil {
				return nil, fmt.Errorf("parsing watched_at for %s: %w", mediaItemID, err)
			}
			watchedAt = parsed.UTC()
		}
		source := entry.Source
		if source == "" {
			source = userstore.WatchHistorySourceLegacy
		}
		identityJSON, _ := json.Marshal(entry.Identity)
		historyIDs = append(historyIDs, id)
		historyItemIDs = append(historyItemIDs, mediaItemID)
		historyWatchedAt = append(historyWatchedAt, watchedAt)
		historyDurations = append(historyDurations, entry.DurationSeconds)
		historyCompleted = append(historyCompleted, entry.Completed)
		historySources = append(historySources, string(source))
		historyIdentities = append(historyIdentities, string(identityJSON))
		historySourceIndex = append(historySourceIndex, entryIndex)
	}

	written := make([]userstore.WatchHistoryEntry, 0, len(historyIDs))
	if len(historyIDs) == 0 || len(marked) == 0 {
		return written, nil
	}
	rows, err := tx.Query(ctx, insertMarkedHistorySQL,
		s.userID, profileID, historyIDs, historyItemIDs, historyWatchedAt,
		historyDurations, historyCompleted, historySources, historyIdentities, marked,
	)
	if err != nil {
		return nil, fmt.Errorf("adding visible history batch: %w", err)
	}
	resolved := make(map[string]time.Time, len(historyIDs))
	for rows.Next() {
		var id, mediaItemID string
		var watchedAt time.Time
		if err := rows.Scan(&id, &mediaItemID, &watchedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning inserted history: %w", err)
		}
		resolved[id] = watchedAt
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating inserted history: %w", err)
	}
	for i, id := range historyIDs {
		watchedAt, ok := resolved[id]
		if !ok {
			continue
		}
		entry := entries[historySourceIndex[i]]
		entry.ID = id
		entry.MediaItemID = historyItemIDs[i]
		if entry.Source == "" {
			entry.Source = userstore.WatchHistorySource(historySources[i])
		}
		entry.WatchedAt = timeToString(watchedAt)
		written = append(written, entry)
	}

	return written, nil
}

// MarkProgressBatch upserts a `completed = TRUE` progress row for every entry
// in mediaItemIDs in a single statement. Used by the jellycompat series
// mark-played path so a 200-episode mark collapses to one INSERT.
func (s *PostgresUserStore) MarkProgressBatch(ctx context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	mediaItemIDs = compactMediaItemIDs(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	_, err := s.pool.Exec(ctx, `
		WITH target(media_item_id) AS (
			SELECT unnest($3::text[])
		),
		visible AS (
			SELECT
				t.media_item_id,
				CASE
					WHEN hhi.hidden_before IS NOT NULL AND $4::timestamptz <= hhi.hidden_before
					THEN hhi.hidden_before + interval '1 second'
					ELSE $4::timestamptz
				END AS updated_at
			FROM target t
			LEFT JOIN user_history_hidden_items hhi
			  ON hhi.user_id = $1
			 AND hhi.profile_id = $2
			 AND hhi.media_item_id = t.media_item_id
		)
		INSERT INTO user_watch_progress
			(user_id, profile_id, media_item_id, completed, position_seconds, duration_seconds, updated_at, resume_at)
		SELECT $1, $2, media_item_id, TRUE, 0, 0, updated_at, $4
		FROM visible
		ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
		SET completed = TRUE,
		    position_seconds = 0,
		    resume_at = EXCLUDED.resume_at,
		    resume_session_id = NULL,
		    last_file_position_seconds = NULL,
		    updated_at = EXCLUDED.updated_at
		WHERE user_watch_progress.completed IS DISTINCT FROM TRUE
		   OR user_watch_progress.updated_at < EXCLUDED.updated_at`,
		s.userID, profileID, mediaItemIDs, updatedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("marking progress batch: %w", err)
	}
	return nil
}

// ClearProgressBatch resets every (user, profile, media_item_id) row to
// `completed = FALSE, position_seconds = 0` in a single UPDATE. Rows that
// don't exist are silently skipped. (Mark-unplayed flows go through
// ClearWatchedState; this remains on the interface for bulk resets.)
func (s *PostgresUserStore) ClearProgressBatch(ctx context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	mediaItemIDs = compactMediaItemIDs(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	// Clear partially-watched rows (completed = FALSE with position_seconds > 0)
	// in addition to fully-completed ones — the prior ClearProgress path
	// DELETE-d the row unconditionally, so any non-default state must be
	// cleared. Skip rows already in the target state (completed = FALSE AND
	// position_seconds = 0) to avoid pointless writes.
	_, err := s.pool.Exec(ctx, `
		UPDATE user_watch_progress
		SET completed = FALSE, position_seconds = 0, last_file_position_seconds = NULL, updated_at = $4
		WHERE user_id = $1 AND profile_id = $2
		  AND media_item_id = ANY($3::text[])
		  AND (completed = TRUE OR position_seconds <> 0)`,
		s.userID, profileID, mediaItemIDs, updatedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("clearing progress batch: %w", err)
	}
	return nil
}

func (s *PostgresUserStore) GetProgress(ctx context.Context, profileID, mediaItemID string) (*userstore.WatchProgress, error) {
	wp, err := scanProgressRow(s.pool.QueryRow(ctx, progressSQL, s.userID, profileID, mediaItemID))
	if err != nil {
		return nil, fmt.Errorf("getting progress: %w", err)
	}
	return wp, nil
}

// progressSQL reads one item's visible progress row: $1 user, $2 profile,
// $3 media item.
const progressSQL = `
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = user_watch_progress.user_id
			  AND hhi.profile_id = user_watch_progress.profile_id
			  AND hhi.media_item_id = user_watch_progress.media_item_id
			  AND user_watch_progress.updated_at <= hhi.hidden_before
		  )`

// scanProgressRow reads the row progressSQL selects, nil when there is none.
func scanProgressRow(row pgx.Row) (*userstore.WatchProgress, error) {
	wp, err := scanWatchProgress(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return wp, err
}

// progressVisibleFrom is the profile scope and hidden-item exclusion every
// progress listing shares ($1 = user_id, $2 = profile_id).
const progressVisibleFrom = `
		FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = user_watch_progress.user_id
			  AND hhi.profile_id = user_watch_progress.profile_id
			  AND hhi.media_item_id = user_watch_progress.media_item_id
			  AND user_watch_progress.updated_at <= hhi.hidden_before
		  )`

// progressListSelect is the projection plus progressVisibleFrom; callers
// append the status predicate, any window predicate, ORDER BY, and LIMIT.
const progressListSelect = `
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds` + progressVisibleFrom

// progressStatusPredicate is the `AND ...` clause for a status filter; empty
// for the full listing.
func progressStatusPredicate(status string) string {
	switch status {
	case "in_progress":
		// position_seconds > 0 (not completed = FALSE): completed rows hold
		// position 0, so a rewatch of a watched item has completed = TRUE with
		// a live resume point and belongs in Continue Watching. The partial
		// index idx_uwp_profile_resumable repeats this predicate; change both
		// together or the in-progress listings fall back to reading every row.
		return " AND position_seconds > 0"
	case "completed":
		return " AND completed = TRUE"
	default:
		return ""
	}
}

func (s *PostgresUserStore) queryProgressRows(ctx context.Context, query string, args ...any) ([]userstore.WatchProgress, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing progress: %w", err)
	}
	defer rows.Close()

	var results []userstore.WatchProgress
	for rows.Next() {
		wp, err := scanWatchProgress(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning progress row: %w", err)
		}
		results = append(results, *wp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating progress rows: %w", err)
	}
	return results, nil
}

func (s *PostgresUserStore) ListProgress(ctx context.Context, profileID, status string, limit, offset int) ([]userstore.WatchProgress, error) {
	query := progressListSelect + progressStatusPredicate(status) + `
		ORDER BY updated_at DESC, media_item_id
		LIMIT $3 OFFSET $4`
	return s.queryProgressRows(ctx, query, s.userID, profileID, limit, offset)
}

func (s *PostgresUserStore) ListProgressItemIDs(ctx context.Context, profileID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT media_item_id`+progressVisibleFrom, s.userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("listing progress item ids: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scanning progress item ids: %w", err)
	}
	return ids, nil
}

// ListCompletedProgressSince compares on the raw column so
// idx_uwp_profile_completed_cursor serves it as a range scan: a row's whole-second
// updated_at is after a bound exactly when the column is at least the bound's
// next whole second.
func (s *PostgresUserStore) ListCompletedProgressSince(ctx context.Context, profileID string, since, until time.Time, limit int) ([]userstore.WatchProgress, error) {
	nextSecond := func(t time.Time) time.Time { return t.UTC().Truncate(time.Second).Add(time.Second) }
	if until.IsZero() {
		query := progressListSelect + progressStatusPredicate("completed") + `
		  AND updated_at >= $3
		ORDER BY updated_at DESC
		LIMIT $4`
		return s.queryProgressRows(ctx, query, s.userID, profileID, nextSecond(since), limit)
	}
	query := progressListSelect + progressStatusPredicate("completed") + `
		  AND updated_at >= $3
		  AND updated_at < $4
		ORDER BY updated_at DESC
		LIMIT $5`
	return s.queryProgressRows(ctx, query, s.userID, profileID, nextSecond(since), nextSecond(until), limit)
}

// progressPageSecond is updated_at at the whole-second precision a progress
// cursor carries. idx_uwp_profile_page_order indexes this expression; change
// both together or every page sorts the whole profile. UTC is spelled out
// because truncating a timestamptz depends on the session's time zone, which
// an index expression cannot.
const progressPageSecond = "date_trunc('second', updated_at AT TIME ZONE 'UTC')"

// ListProgressPage pages by keyset. The column keeps microseconds but the
// WatchProgress.UpdatedAt string the key is built from is whole seconds
// (timeToString), so both the sort and the comparison run on
// progressPageSecond: the key then round-trips exactly and a sub-second
// neighbor is never skipped or repeated. Ties within a second are broken by
// media_item_id, which the primary key makes unique per profile.
func (s *PostgresUserStore) ListProgressPage(ctx context.Context, profileID, status string, after *userstore.ProgressKey, limit int) ([]userstore.WatchProgress, error) {
	args := []any{s.userID, profileID}
	query := progressListSelect + progressStatusPredicate(status)
	if after != nil {
		updatedAt, err := time.Parse(time.RFC3339Nano, after.UpdatedAt)
		if err != nil {
			return nil, fmt.Errorf("parsing progress key: %w", err)
		}
		args = append(args, updatedAt, after.MediaItemID)
		query += fmt.Sprintf(`
		  AND (%s, media_item_id) < ($%d::timestamptz AT TIME ZONE 'UTC', $%d)`, progressPageSecond, len(args)-1, len(args))
	}
	args = append(args, limit)
	query += fmt.Sprintf(`
		ORDER BY %s DESC, media_item_id DESC
		LIMIT $%d`, progressPageSecond, len(args))
	return s.queryProgressRows(ctx, query, args...)
}

// ListProgressFiltered mirrors the status branches of ListProgress and AND-s in
// an EXISTS pre-filter so the requested item types and/or library are resolved
// in SQL instead of after a full-set scan. Movies/series resolve through
// media_items; episodes live in the separate episodes table joined via
// series_id → media_items (a plain media_items join would miss them); the
// optional library predicate hits media_item_libraries. With
// `ORDER BY updated_at DESC`, the completed branch's `completed = TRUE` keeps
// idx_uwp_profile_completed_cursor in play and the in_progress branch's
// `position_seconds > 0` keeps idx_uwp_profile_resumable in play, while the
// EXISTS sub-selects ride media_item_libraries_pkey. The filter is coarse
// (callers re-check access/parental exclusions over the hydrated rows), and an
// empty types slice with a nil libraryID degrades to the plain status listing.
func (s *PostgresUserStore) ListProgressFiltered(ctx context.Context, profileID, status string, types []string, libraryID *int, limit, offset int) ([]userstore.WatchProgress, error) {
	args := []any{s.userID, profileID}

	var statusClause string
	switch status {
	case "in_progress":
		statusClause = "position_seconds > 0"
	case "completed":
		statusClause = "completed = TRUE"
	default:
		statusClause = "TRUE"
	}

	var filterClause string
	filterClause, args = buildProgressCatalogFilter(types, libraryID, args)

	args = append(args, limit, offset)
	limitPlaceholder := fmt.Sprintf("$%d", len(args)-1)
	offsetPlaceholder := fmt.Sprintf("$%d", len(args))

	query := `
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND ` + statusClause + filterClause + `
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = user_watch_progress.user_id
			  AND hhi.profile_id = user_watch_progress.profile_id
			  AND hhi.media_item_id = user_watch_progress.media_item_id
			  AND user_watch_progress.updated_at <= hhi.hidden_before
		  )
		ORDER BY updated_at DESC
		LIMIT ` + limitPlaceholder + ` OFFSET ` + offsetPlaceholder

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing filtered progress: %w", err)
	}
	defer rows.Close()

	var results []userstore.WatchProgress
	for rows.Next() {
		wp, err := scanWatchProgress(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning progress row: %w", err)
		}
		results = append(results, *wp)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating progress rows: %w", err)
	}
	return results, nil
}

// buildProgressCatalogFilter builds the EXISTS pre-filter that constrains
// user_watch_progress rows to the requested item types and/or library. It
// appends any new bind args to args and returns the SQL fragment (a leading
// " AND (...)" or empty when no filter applies) plus the grown args slice.
func buildProgressCatalogFilter(types []string, libraryID *int, args []any) (string, []any) {
	wantEpisode := false
	nonEpisode := make([]string, 0, len(types))
	for _, t := range types {
		switch lt := strings.ToLower(strings.TrimSpace(t)); lt {
		case "":
			// skip blanks
		case "episode":
			wantEpisode = true
		default:
			nonEpisode = append(nonEpisode, lt)
		}
	}

	typed := len(nonEpisode) > 0 || wantEpisode
	if !typed && libraryID == nil {
		return "", args
	}

	// A library-only request (no types) must match both movies and episodes in
	// that library, so include both branches when no type was requested.
	includeMovie := !typed || len(nonEpisode) > 0
	includeEpisode := !typed || wantEpisode

	var typePlaceholder, libPlaceholder string
	if len(nonEpisode) > 0 {
		args = append(args, nonEpisode)
		typePlaceholder = fmt.Sprintf("$%d", len(args))
	}
	if libraryID != nil {
		args = append(args, *libraryID)
		libPlaceholder = fmt.Sprintf("$%d", len(args))
	}

	branches := make([]string, 0, 2)
	if includeMovie {
		var sb strings.Builder
		sb.WriteString("EXISTS (SELECT 1 FROM media_items mi")
		if libPlaceholder != "" {
			sb.WriteString(" JOIN media_item_libraries mil ON mi.content_id = mil.content_id")
		}
		sb.WriteString(" WHERE mi.content_id = user_watch_progress.media_item_id")
		if typePlaceholder != "" {
			sb.WriteString(" AND lower(mi.type) = ANY(" + typePlaceholder + ")")
		}
		if libPlaceholder != "" {
			sb.WriteString(" AND mil.media_folder_id = " + libPlaceholder)
		}
		sb.WriteString(")")
		branches = append(branches, sb.String())
	}
	if includeEpisode {
		var sb strings.Builder
		sb.WriteString("EXISTS (SELECT 1 FROM episodes e")
		if libPlaceholder != "" {
			sb.WriteString(" JOIN media_items si ON e.series_id = si.content_id")
			sb.WriteString(" JOIN media_item_libraries mil ON si.content_id = mil.content_id")
		}
		sb.WriteString(" WHERE e.content_id = user_watch_progress.media_item_id")
		if libPlaceholder != "" {
			sb.WriteString(" AND mil.media_folder_id = " + libPlaceholder)
		}
		sb.WriteString(")")
		branches = append(branches, sb.String())
	}

	return " AND (" + strings.Join(branches, " OR ") + ")", args
}

// visibleProgressSQL hides a progress row written at or before the profile's
// history-hide marker for that item.
func visibleProgressSQL(alias string) string {
	return fmt.Sprintf(`NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = %[1]s.user_id
			  AND hhi.profile_id = %[1]s.profile_id
			  AND hhi.media_item_id = %[1]s.media_item_id
			  AND %[1]s.updated_at <= hhi.hidden_before
		  )`, alias)
}

// Compile-time capability check: catalog play-target resolution joins this
// store's progress relation directly (see userstore.CatalogProgressRelationStore).
var _ userstore.CatalogProgressRelationStore = (*PostgresUserStore)(nil)

// CatalogProgressRelation returns a profile's visible progress as a SQL
// relation for catalog queries, numbering its parameters from firstArg. It
// applies only when catalog shares this account's database; separate databases
// and other progress backends keep using ListProgressByMediaItems. updated_at
// has the second precision ListProgressByMediaItems reports, so ordering ties
// match the backend-neutral path; written_at is the same time in full, which
// ListProgress orders by, and event_at is the play date.
func (s *PostgresUserStore) CatalogProgressRelation(pool *pgxpool.Pool, userID int, profileID string, firstArg int) (string, []any, bool) {
	if s == nil || pool == nil || s.pool != pool || s.userID != userID {
		return "", nil, false
	}
	return fmt.Sprintf(`(
		SELECT user_watch_progress.media_item_id, user_watch_progress.position_seconds,
		       user_watch_progress.completed,
		       date_trunc('second', user_watch_progress.updated_at) AS updated_at,
		       user_watch_progress.updated_at AS written_at, user_watch_progress.event_at
		FROM user_watch_progress
		WHERE user_watch_progress.user_id = $%d AND user_watch_progress.profile_id = $%d
		  AND %s
	)`, firstArg, firstArg+1, visibleProgressSQL("user_watch_progress")), []any{s.userID, profileID}, true
}

func (s *PostgresUserStore) ListProgressByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]userstore.WatchProgress, error) {
	return (watchedBatchReader{db: s.pool, userID: s.userID}).ListProgressByMediaItems(ctx, profileID, mediaItemIDs)
}

func (s watchedBatchReader) ListProgressByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]userstore.WatchProgress, error) {
	result := make(map[string]userstore.WatchProgress, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}

	// Keep one statement shape for every batch size. Expanding IDs into IN
	// parameters can make a reused plan scan all profile progress and compare
	// each row against thousands of parameters instead of using the item index.
	rows, err := s.db.Query(ctx, `
		SELECT profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
		       last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3::text[])
		  AND `+visibleProgressSQL("user_watch_progress"),
		s.userID, profileID, mediaItemIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("listing progress by media items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		wp, err := scanWatchProgress(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning progress row: %w", err)
		}
		result[wp.MediaItemID] = *wp
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating progress rows: %w", err)
	}
	return result, nil
}

// Compile-time capability check: the Postgres store computes series and season
// episode rollups in SQL (see userstore.SeriesEpisodeRollupStore).
var _ userstore.SeriesEpisodeRollupStore = (*PostgresUserStore)(nil)

// SeriesEpisodeWatchCounts aggregates per-series episode watch state in one
// query. It replaces the ListBySeriesIDs + chunked
// ListProgressWithCompletedHistory fanout that materialized every episode of
// every requested series (a 50-series page of an episode-heavy library
// expanded to 32k episode rows and ~65 sequential queries, ~17s measured).
//
// Semantics mirror the chunked path exactly:
//   - episodes count when they are available (episode_libraries row — the same
//     predicate as catalog's episode listings);
//   - a progress row is visible unless hidden via user_history_hidden_items
//     (updated_at <= hidden_before), matching ListProgressByMediaItems;
//   - watched = visible completed progress OR a visible completed history row
//     (watched_at <= hidden_before hides it), matching the completed-history
//     fold in userstore.ListProgressWithCompletedHistory;
//   - in-progress = not watched and visible position_seconds > 0, matching
//     catalog.EpisodeRollupUserData.
//
// Series with no available episodes produce no row, so callers keep the same
// "no rollup" behavior the episode-list path had for them. A page of several
// series reads the profile's rows by series key range (seriesWatchCountsSQL)
// instead of walking every episode.
func (s *PostgresUserStore) SeriesEpisodeWatchCounts(ctx context.Context, profileID string, seriesIDs []string) (map[string]userstore.SeriesWatchCounts, error) {
	if len(seriesIDs) == 0 {
		return map[string]userstore.SeriesWatchCounts{}, nil
	}
	if len(seriesIDs) == 1 {
		return queryOneSeriesWatchCounts[string](ctx, s, `SELECT e.series_id,`+oneSeriesWatchCountsSQL+`
		  AND e.series_id = $3
		GROUP BY e.series_id`, profileID, seriesIDs[0])
	}
	return s.querySeriesWatchCounts(ctx, profileID, seriesIDs)
}

// SeriesLatestViewedAt is SeriesEpisodeRollupStore's date viewed rollup. A
// plain join leaves the planner free to hash the profile's plays or look up
// each episode's, as with the watch-count rollups above.
func (s *PostgresUserStore) SeriesLatestViewedAt(ctx context.Context, profileID string, seriesIDs []string) (map[string]string, error) {
	result := make(map[string]string, len(seriesIDs))
	if len(seriesIDs) == 0 {
		return result, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT e.series_id, MAX(v.viewed_at)
		FROM episodes e
		JOIN (
			SELECT h.media_item_id, h.watched_at AS viewed_at
			FROM user_watch_history h
			WHERE h.user_id = $1
			  AND h.profile_id = $2
			  AND h.completed = TRUE`+completedHistoryVisibleSQL+`
			UNION ALL
			SELECT p.media_item_id, p.updated_at
			FROM user_watch_progress p
			WHERE p.user_id = $1
			  AND p.profile_id = $2
			  AND p.completed = TRUE
			  AND `+visibleProgressSQL("p")+`
		) v ON v.media_item_id = e.content_id
		WHERE e.series_id = ANY($3::text[])
		GROUP BY e.series_id`, s.userID, profileID, seriesIDs)
	if err != nil {
		return nil, fmt.Errorf("listing series viewed times: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var seriesID string
		var viewedAt time.Time
		if err := rows.Scan(&seriesID, &viewedAt); err != nil {
			return nil, fmt.Errorf("scanning series viewed time: %w", err)
		}
		result[seriesID] = timeToString(viewedAt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating series viewed times: %w", err)
	}
	return result, nil
}

// SeriesSeasonWatchCounts is SeriesEpisodeWatchCounts for one series, grouped
// by episode season number like catalog's ListBySeriesGroupedBySeason. The
// season list reads each season's episode count from it as well.
func (s *PostgresUserStore) SeriesSeasonWatchCounts(ctx context.Context, profileID, seriesID string) (map[int]userstore.SeriesWatchCounts, error) {
	return queryOneSeriesWatchCounts[int](ctx, s, `SELECT e.season_number,`+oneSeriesWatchCountsSQL+`
		  AND e.series_id = $3
		GROUP BY e.season_number`, profileID, seriesID)
}

// SeasonEpisodeWatchCounts is SeriesEpisodeWatchCounts grouped by season row
// ID, matching catalog's ListBySeasonID.
func (s *PostgresUserStore) SeasonEpisodeWatchCounts(ctx context.Context, profileID string, seasonIDs []string) (map[string]userstore.SeriesWatchCounts, error) {
	if len(seasonIDs) == 0 {
		return map[string]userstore.SeriesWatchCounts{}, nil
	}
	return queryEpisodeWatchCounts[string](ctx, s, `SELECT e.season_id,`+episodeWatchCountsSQL+`
		  AND e.season_id = ANY($3::text[])
		GROUP BY e.season_id`, profileID, seasonIDs)
}

// episodeWatchCountsSQL is the per-episode rollup of the season variant. It
// selects its grouping column first, then appends its $3 parent filter and
// GROUP BY.
var episodeWatchCountsSQL = fmt.Sprintf(episodeWatchCountsTemplate, "")

// oneSeriesWatchCountsSQL is episodeWatchCountsSQL for one series. OFFSET 0
// keeps its completed-history check a key lookup per episode, so the work
// follows the series' episode count whatever the profile's history. Without
// it a plan can hash the profile's whole history instead, and a generic plan
// prices that hash for the average profile: for a profile with 53k history
// rows it took about 100 ms where the lookups take under 1 ms. Pages of
// seasons keep the planner's choice, since hashing a short history beats a
// lookup for each of their many episodes.
var oneSeriesWatchCountsSQL = fmt.Sprintf(episodeWatchCountsTemplate, "OFFSET 0")

const episodeWatchCountsTemplate = `
		       COUNT(*)::int,
		       COUNT(*) FILTER (WHERE ws.watched)::int,
		       COUNT(*) FILTER (WHERE NOT ws.watched AND ws.resumable)::int
		FROM episodes e
		LEFT JOIN user_watch_progress p
		       ON p.user_id = $1 AND p.profile_id = $2 AND p.media_item_id = e.content_id
		      AND NOT EXISTS (
		          SELECT 1 FROM user_history_hidden_items hh
		          WHERE hh.user_id = p.user_id AND hh.profile_id = p.profile_id
		            AND hh.media_item_id = p.media_item_id AND p.updated_at <= hh.hidden_before
		      )
		CROSS JOIN LATERAL (
		    SELECT
		        COALESCE(p.completed, FALSE) OR EXISTS (
		            SELECT 1 FROM user_watch_history h
		            WHERE h.user_id = $1 AND h.profile_id = $2 AND h.media_item_id = e.content_id
		              AND h.completed = TRUE
		              AND NOT EXISTS (
		                  SELECT 1 FROM user_history_hidden_items hh
		                  WHERE hh.user_id = h.user_id AND hh.profile_id = h.profile_id
		                    AND hh.media_item_id = h.media_item_id AND h.watched_at <= hh.hidden_before
		              )
		              %s
		        ) AS watched,
		        COALESCE(p.position_seconds, 0) > 0 AS resumable
		) ws
		WHERE EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id)`

// queryEpisodeWatchCounts runs one episodeWatchCountsSQL rollup and keys the
// counts by its grouping column.
func queryEpisodeWatchCounts[K comparable](ctx context.Context, s *PostgresUserStore, query, profileID string, parent any) (map[K]userstore.SeriesWatchCounts, error) {
	rows, err := s.pool.Query(ctx, query, s.userID, profileID, parent)
	if err != nil {
		return nil, fmt.Errorf("aggregating episode watch counts: %w", err)
	}
	defer rows.Close()

	result := make(map[K]userstore.SeriesWatchCounts)
	if err := scanEpisodeWatchCounts(rows, result); err != nil {
		return nil, err
	}
	return result, nil
}

// queryOneSeriesWatchCounts runs a oneSeriesWatchCountsSQL rollup on the
// connection's generic plan. Planning it takes 1-2 ms, more than running it
// for most series, and PostgreSQL would plan it again on every call because
// the generic plan is priced for an average series.
func queryOneSeriesWatchCounts[K comparable](ctx context.Context, s *PostgresUserStore, query, profileID, seriesID string) (map[K]userstore.SeriesWatchCounts, error) {
	result := make(map[K]userstore.SeriesWatchCounts)
	err := readtx.Query(ctx, s.pool, query, []any{s.userID, profileID, seriesID}, func(rows pgx.Rows) error {
		return scanEpisodeWatchCounts(rows, result)
	}, readtx.GenericPlan)
	if err != nil {
		return nil, fmt.Errorf("aggregating episode watch counts: %w", err)
	}
	return result, nil
}

func scanEpisodeWatchCounts[K comparable](rows pgx.Rows, result map[K]userstore.SeriesWatchCounts) error {
	for rows.Next() {
		var key K
		var counts userstore.SeriesWatchCounts
		if err := rows.Scan(&key, &counts.TotalEpisodes, &counts.WatchedCount, &counts.InProgressCount); err != nil {
			return fmt.Errorf("scanning episode watch counts: %w", err)
		}
		result[key] = counts
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating episode watch counts: %w", err)
	}
	return nil
}

// UpdateProgressHints writes the version hints of an existing progress row.
// Playback writes its hints with the position instead. Repeating the stored
// hints matches no row: the stamp trigger restamps
// synced_seq on every update, which would resend an unchanged row to every
// offline-sync device.
func (s *PostgresUserStore) UpdateProgressHints(ctx context.Context, profileID, mediaItemID string, hints userstore.VersionHints) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE user_watch_progress
		SET last_file_id = $4, last_resolution = $5, last_hdr = $6, last_codec_video = $7, last_edition_key = $8
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
		  AND (last_file_id IS DISTINCT FROM $4 OR last_resolution IS DISTINCT FROM $5 OR last_hdr IS DISTINCT FROM $6
		       OR last_codec_video IS DISTINCT FROM $7 OR last_edition_key IS DISTINCT FROM $8)`,
		s.userID, profileID, mediaItemID,
		hints.FileID, hints.Resolution, hints.HDR, hints.CodecVideo, nilIfEmpty(hints.EditionKey),
	)
	if err != nil {
		return fmt.Errorf("updating progress hints: %w", err)
	}
	return nil
}

func nilIfEmpty(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

func (s *PostgresUserStore) AddHistory(ctx context.Context, entry userstore.WatchHistoryEntry) error {
	if entry.ID == "" {
		entry.ID = generateUUID()
	}
	if entry.WatchedAt == "" {
		entry.WatchedAt = nowUTC()
	}
	if entry.Source == "" {
		entry.Source = userstore.WatchHistorySourceLegacy
	}
	watchedAt, err := time.Parse(time.RFC3339Nano, entry.WatchedAt)
	if err != nil {
		return fmt.Errorf("parsing history watched_at: %w", err)
	}
	suppressed, err := s.historyIsHidden(ctx, entry.ProfileID, entry.MediaItemID, watchedAt)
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
	_, err = s.pool.Exec(ctx, `
		INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		entry.ID, s.userID, entry.ProfileID, entry.MediaItemID,
		watchedAt, entry.DurationSeconds, entry.Completed, entry.Source,
		string(identityJSON),
	)
	if err != nil {
		return fmt.Errorf("adding history entry: %w", err)
	}
	return nil
}

func (s *PostgresUserStore) AddVisibleHistory(ctx context.Context, entry userstore.WatchHistoryEntry) (userstore.WatchHistoryEntry, error) {
	return s.addVisibleHistory(ctx, lockedStatement{s, entry.ProfileID}, entry)
}

func (s *PostgresUserStore) addVisibleHistory(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, entry userstore.WatchHistoryEntry) (userstore.WatchHistoryEntry, error) {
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
	var watchedAt time.Time
	if err := db.QueryRow(ctx, `
		WITH visible AS (
			SELECT
				CASE
					WHEN hhi.hidden_before IS NOT NULL AND $5::timestamptz <= hhi.hidden_before
					THEN hhi.hidden_before + interval '1 second'
					ELSE $5::timestamptz
				END AS watched_at
			FROM (SELECT 1) seed
			LEFT JOIN user_history_hidden_items hhi
			  ON hhi.user_id = $2
			 AND hhi.profile_id = $3
			 AND hhi.media_item_id = $4
		)
		INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
		SELECT $1, $2, $3, $4, watched_at, $6, $7, $8, $9
		FROM visible
		ON CONFLICT (user_id, id) DO UPDATE SET completed = TRUE,
			-- A play a mark unwatched kept takes the new watch's time, so the
			-- completion counts as watched.
			watched_at = CASE WHEN EXISTS (
				SELECT 1 FROM user_history_hidden_items hhi
				WHERE hhi.user_id = user_watch_history.user_id
				  AND hhi.profile_id = user_watch_history.profile_id
				  AND hhi.media_item_id = user_watch_history.media_item_id
				  AND user_watch_history.watched_at <= hhi.hidden_before
			) THEN EXCLUDED.watched_at ELSE user_watch_history.watched_at END
		WHERE NOT user_watch_history.completed AND EXCLUDED.completed
		RETURNING watched_at`,
		entry.ID, s.userID, entry.ProfileID, entry.MediaItemID, entry.WatchedAt,
		entry.DurationSeconds, entry.Completed, entry.Source, string(identityJSON),
	).Scan(&watchedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return entry, userstore.ErrHistoryEntryExists
		}
		return entry, fmt.Errorf("adding visible history entry: %w", err)
	}
	entry.WatchedAt = timeToString(watchedAt)
	return entry, nil
}

func (s *PostgresUserStore) AddHistoryIfMissing(ctx context.Context, entry userstore.WatchHistoryEntry) (bool, error) {
	if entry.ID == "" {
		entry.ID = generateUUID()
	}
	if entry.WatchedAt == "" {
		entry.WatchedAt = nowUTC()
	}
	if entry.Source == "" {
		entry.Source = userstore.WatchHistorySourceLegacy
	}
	watchedAt, err := time.Parse(time.RFC3339Nano, entry.WatchedAt)
	if err != nil {
		return false, fmt.Errorf("parsing imported history watched_at: %w", err)
	}
	identityJSON, err := json.Marshal(entry.Identity)
	if err != nil {
		return false, fmt.Errorf("marshaling watch identity: %w", err)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin imported history: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Shared with RemoveHistoryItems. The next statement gets a fresh READ
	// COMMITTED snapshot after any concurrent import or hide has committed.
	if err := LockHistoryCutoff(ctx, tx, s.userID, entry.ProfileID); err != nil {
		return false, err
	}
	// The watermark is compared at full precision ($5), so an import later in
	// the same second as a removal is kept. It is stored at the whole second
	// ($10), as imports always were, unless that second is at or before the
	// watermark; then it keeps its precise time to stay visible. Any row in the
	// same second counts as the same play, whichever precision it was kept at,
	// except a play an unmark kept in history at or before the watermark, and
	// except a partial row for a completion: a stop earlier in the second must
	// not hide the play's completion.
	tag, err := tx.Exec(ctx, `
        WITH visible AS (
            SELECT CASE
                WHEN hhi.hidden_before IS NULL OR $10::timestamptz > hhi.hidden_before THEN $10::timestamptz
                ELSE $5::timestamptz
            END AS watched_at
            FROM (SELECT 1) seed
            LEFT JOIN user_history_hidden_items hhi
              ON hhi.user_id = $2 AND hhi.profile_id = $3 AND hhi.media_item_id = $4
            WHERE hhi.hidden_before IS NULL OR $5::timestamptz > hhi.hidden_before
        )
        INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
        SELECT $1, $2, $3, $4, visible.watched_at, $6, $7, $8, $9
        FROM visible
        WHERE NOT EXISTS (
            SELECT 1 FROM user_watch_history h
            WHERE h.user_id = $2 AND h.profile_id = $3 AND h.media_item_id = $4
              AND h.watched_at >= $10::timestamptz AND h.watched_at < $10::timestamptz + interval '1 second'
              AND (h.completed OR NOT $7::boolean)
              AND NOT EXISTS (
                SELECT 1 FROM user_history_hidden_items hhi
                WHERE hhi.user_id = h.user_id AND hhi.profile_id = h.profile_id
                  AND hhi.media_item_id = h.media_item_id AND h.watched_at <= hhi.hidden_before
              )
        )`,
		entry.ID, s.userID, entry.ProfileID, entry.MediaItemID, watchedAt, entry.DurationSeconds, entry.Completed, entry.Source, string(identityJSON),
		watchedAt.Truncate(time.Second))
	if err != nil {
		return false, fmt.Errorf("adding missing history: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit imported history: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// LockHistoryCutoff serializes a profile's history imports, resets, and
// cutoff-aware progress writes across API nodes. Read the cutoff in a separate
// statement after acquiring this lock under READ COMMITTED, so a concurrent
// reset's committed cutoff is visible. It is userstore.LockImportedHistory,
// which a restore's merge of plays and hides takes too.
func LockHistoryCutoff(ctx context.Context, tx pgx.Tx, userID int, profileID string) error {
	return userstore.LockImportedHistory(ctx, tx, userID, profileID)
}

// historyListSelect lists plays from the history-listing cutoff, so a mark
// unwatched leaves them listed. A NULL removed_before predates the column and
// reads as hidden_before.
const historyListSelect = `
		SELECT h.id, h.profile_id, h.media_item_id, h.watched_at, h.duration_seconds, h.completed, h.source, h.watch_identity::text
		FROM user_watch_history h
		WHERE h.user_id = $1 AND h.profile_id = $2
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = h.user_id
			  AND hhi.profile_id = h.profile_id
			  AND hhi.media_item_id = h.media_item_id
			  AND h.watched_at <= COALESCE(hhi.removed_before, hhi.hidden_before)
		  )`

func (s *PostgresUserStore) ListHistory(ctx context.Context, profileID string, limit, offset int) ([]userstore.WatchHistoryEntry, error) {
	return s.queryHistoryRows(ctx, historyListSelect+`
		ORDER BY watched_at DESC
		LIMIT $3 OFFSET $4`,
		s.userID, profileID, limit, offset,
	)
}

// ListHistoryPage pages by keyset over (watched_at DESC, id DESC). The key's
// watched_at is the whole-second RFC 3339 string the rows are read back as
// (timeToString), so both the sort and the comparison run on
// date_trunc('second', watched_at): the key then round-trips exactly and a
// sub-second neighbor is never skipped or repeated. Ties within a second are
// broken by the unique row id.
func (s *PostgresUserStore) ListHistoryPage(ctx context.Context, profileID string, after *userstore.HistoryKey, limit int) ([]userstore.WatchHistoryEntry, error) {
	args := []any{s.userID, profileID}
	query := historyListSelect
	if after != nil {
		watchedAt, err := time.Parse(time.RFC3339Nano, after.WatchedAt)
		if err != nil {
			return nil, fmt.Errorf("parsing history key: %w", err)
		}
		args = append(args, watchedAt, after.ID)
		query += fmt.Sprintf(`
		  AND (date_trunc('second', h.watched_at), h.id) < ($%d::timestamptz, $%d)`, len(args)-1, len(args))
	}
	args = append(args, limit)
	query += fmt.Sprintf(`
		ORDER BY date_trunc('second', h.watched_at) DESC, h.id DESC
		LIMIT $%d`, len(args))
	return s.queryHistoryRows(ctx, query, args...)
}

func (s *PostgresUserStore) queryHistoryRows(ctx context.Context, query string, args ...any) ([]userstore.WatchHistoryEntry, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing history: %w", err)
	}
	defer rows.Close()

	var results []userstore.WatchHistoryEntry
	for rows.Next() {
		entry, err := scanWatchHistoryEntry(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning history row: %w", err)
		}
		results = append(results, *entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating history rows: %w", err)
	}
	return results, nil
}

func (s *PostgresUserStore) ListCompletedHistory(ctx context.Context, query userstore.CompletedHistoryQuery) ([]userstore.WatchHistoryEntry, error) {
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	includeSources, excludeSources, mediaItemIDs := completedHistoryFilterArgs(query.MediaItemIDs, query.IncludeSources, query.ExcludeSources)
	args := []any{s.userID, query.ProfileID, includeSources, excludeSources, mediaItemIDs, limit, query.Offset}
	// The key compares at watched_at's full precision, and the planner turns
	// the row comparison into an index bound, so a page reads only its rows.
	keyset := ""
	if query.After != nil {
		watchedAt, err := time.Parse(time.RFC3339Nano, query.After.WatchedAt)
		if err != nil {
			return nil, fmt.Errorf("parsing completed history key: %w", err)
		}
		args = append(args, watchedAt, query.After.ID)
		keyset = `
		  AND (h.watched_at, h.id) > ($8::timestamptz, $9)`
	}
	rows, err := s.pool.Query(ctx, `
		SELECT h.id, h.profile_id, h.media_item_id, h.watched_at, h.duration_seconds, h.completed, h.source, h.watch_identity::text
		FROM user_watch_history h
		WHERE h.user_id = $1
		  AND h.profile_id = $2
		  AND h.completed = true
		  AND (cardinality($3::text[]) = 0 OR h.source = ANY($3::text[]))
		  AND (cardinality($4::text[]) = 0 OR h.source <> ALL($4::text[]))
		  AND (cardinality($5::text[]) = 0 OR h.media_item_id = ANY($5::text[]))
		`+completedHistoryVisibleSQL+keyset+`
		ORDER BY h.watched_at ASC, h.id ASC
		LIMIT $6 OFFSET $7`,
		profilePlanArgs(args...)...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing completed history: %w", err)
	}
	defer rows.Close()

	var results []userstore.WatchHistoryEntry
	for rows.Next() {
		entry, err := scanWatchHistoryEntry(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning completed history row: %w", err)
		}
		results = append(results, *entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating completed history rows: %w", err)
	}
	return results, nil
}

func (s *PostgresUserStore) ListCompletedHistoryItems(ctx context.Context, query userstore.CompletedHistoryItemQuery) ([]userstore.CompletedHistoryItem, error) {
	includeSources, excludeSources, mediaItemIDs := completedHistoryFilterArgs(query.MediaItemIDs, query.IncludeSources, query.ExcludeSources)
	rows, err := s.pool.Query(ctx, `
		SELECT h.media_item_id, MAX(h.watched_at), COUNT(*)
		FROM user_watch_history h
		WHERE h.user_id = $1
		  AND h.profile_id = $2
		  AND h.completed = true
		  AND (cardinality($3::text[]) = 0 OR h.source = ANY($3::text[]))
		  AND (cardinality($4::text[]) = 0 OR h.source <> ALL($4::text[]))
		  AND (cardinality($5::text[]) = 0 OR h.media_item_id = ANY($5::text[]))
		`+completedHistoryVisibleSQL+`
		GROUP BY h.media_item_id
		ORDER BY h.media_item_id ASC`,
		profilePlanArgs(s.userID, query.ProfileID, includeSources, excludeSources, mediaItemIDs)...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing completed history items: %w", err)
	}
	defer rows.Close()

	var results []userstore.CompletedHistoryItem
	for rows.Next() {
		var item userstore.CompletedHistoryItem
		var watchedAt time.Time
		if err := rows.Scan(&item.MediaItemID, &watchedAt, &item.PlayCount); err != nil {
			return nil, fmt.Errorf("scanning completed history item: %w", err)
		}
		item.WatchedAt = timeToString(watchedAt)
		results = append(results, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating completed history items: %w", err)
	}
	return results, nil
}

func (s *PostgresUserStore) VisibleHistoryTimestamps(ctx context.Context, profileID string, mediaItemIDs []string, at time.Time) (map[string]string, error) {
	mediaItemIDs = compactMediaItemIDs(mediaItemIDs)
	result := make(map[string]string, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	rows, err := s.pool.Query(ctx, `
		SELECT t.media_item_id, hhi.hidden_before
		FROM unnest($3::text[]) AS t(media_item_id)
		LEFT JOIN user_history_hidden_items hhi
		  ON hhi.user_id = $1
		 AND hhi.profile_id = $2
		 AND hhi.media_item_id = t.media_item_id`,
		s.userID, profileID, mediaItemIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("listing visible history timestamps: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var mediaItemID string
		var hiddenBefore sql.NullTime
		if err := rows.Scan(&mediaItemID, &hiddenBefore); err != nil {
			return nil, fmt.Errorf("scanning visible history timestamp: %w", err)
		}
		result[mediaItemID] = visibleTimestampAfterHiddenTime(at, hiddenBefore)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating visible history timestamps: %w", err)
	}
	return result, nil
}

const completedHistoryVisibleSQL = `
		  AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = h.user_id
			  AND hhi.profile_id = h.profile_id
			  AND hhi.media_item_id = h.media_item_id
			  AND h.watched_at <= hhi.hidden_before
		)`

func completedHistoryFilterArgs(
	mediaItemIDs []string,
	includeSources []userstore.WatchHistorySource,
	excludeSources []userstore.WatchHistorySource,
) ([]string, []string, []string) {
	include := make([]string, 0, len(includeSources))
	for _, source := range includeSources {
		include = append(include, string(source))
	}
	exclude := make([]string, 0, len(excludeSources))
	for _, source := range excludeSources {
		exclude = append(exclude, string(source))
	}
	return include, exclude, compactMediaItemIDs(mediaItemIDs)
}

func (s *PostgresUserStore) RemoveHistoryItems(
	ctx context.Context,
	profileID string,
	mediaItemIDs []string,
	removedAt time.Time,
) error {
	return s.RemoveHistoryWithBookmarks(ctx, profileID, mediaItemIDs, mediaItemIDs, removedAt)
}

// Personal history and party state share one transaction, including when a
// series only has a party bookmark on an episode whose file is gone.
func (s *PostgresUserStore) RemoveHistoryWithBookmarks(ctx context.Context, profileID string, mediaItemIDs, partyIDs []string, removedAt time.Time) error {
	if len(mediaItemIDs) == 0 && len(partyIDs) == 0 {
		return nil
	}
	if removedAt.IsZero() {
		removedAt = time.Now().UTC()
	}
	return s.inHistoryCutoffTx(ctx, "remove history items", func(tx pgx.Tx) error {
		if err := s.removeHistoryItems(ctx, tx, profileID, mediaItemIDs, removedAt); err != nil {
			return err
		}
		return userstore.RemovePartyHistory(ctx, tx, s.userID, profileID, partyIDs, removedAt)
	})
}

// ClearWatchedState marks the items unwatched without touching their history.
func (s *PostgresUserStore) ClearWatchedState(
	ctx context.Context,
	profileID string,
	mediaItemIDs []string,
	clearedAt time.Time,
) error {
	if len(compactMediaItemIDs(mediaItemIDs)) == 0 {
		return nil
	}
	return s.inHistoryCutoffTx(ctx, "clear watched state", func(tx pgx.Tx) error {
		return s.clearWatchedState(ctx, tx, profileID, mediaItemIDs, clearedAt)
	})
}

// ClearWatchedStateUnless reads and clears under the profile's history lock,
// which live playback writes hold shared: one of them commits before the read,
// or waits and lands after the clear.
func (s *PostgresUserStore) ClearWatchedStateUnless(
	ctx context.Context,
	profileID, mediaItemID string,
	clearedAt time.Time,
	keep func(*userstore.WatchProgress) (bool, error),
) (bool, error) {
	cleared := false
	err := s.inHistoryCutoffTx(ctx, "clear watched state", func(tx pgx.Tx) error {
		if err := LockHistoryCutoff(ctx, tx, s.userID, profileID); err != nil {
			return err
		}
		progress, err := scanProgressRow(tx.QueryRow(ctx, progressSQL, s.userID, profileID, mediaItemID))
		if err != nil {
			return fmt.Errorf("getting progress: %w", err)
		}
		if kept, err := keep(progress); err != nil || kept {
			return err
		}
		cleared = true
		return s.clearWatchedState(ctx, tx, profileID, []string{mediaItemID}, clearedAt)
	})
	if err != nil {
		return false, err
	}
	return cleared, nil
}

func (s *PostgresUserStore) inHistoryCutoffTx(ctx context.Context, op string, fn func(pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin %s: %w", op, err)
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit %s: %w", op, err)
	}
	return nil
}

// removeHistoryItems raises both cutoffs, then deletes the plays at or before
// the listing cutoff and the progress rows.
func (s *PostgresUserStore) removeHistoryItems(ctx context.Context, tx pgx.Tx, profileID string, mediaItemIDs []string, removedAt time.Time) error {
	mediaItemIDs = compactMediaItemIDs(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		// A fileless episode can have only a joint bookmark. Hold the
		// same lock even when there are no personal cutoffs to raise.
		return LockHistoryCutoff(ctx, tx, s.userID, profileID)
	}
	cutoffs, err := s.raiseHistoryCutoffs(ctx, tx, profileID, mediaItemIDs, removedAt, true)
	if err != nil {
		return err
	}
	// Delete against the cutoffs just stored, not a join to
	// user_history_hidden_items. That table can hold thousands of rows this
	// transaction inserted while its statistics still say it is empty, and the
	// planner then re-reads it for every history row: tens of seconds for a
	// show of thousands of episodes (#2997).
	ids := make([]string, 0, len(cutoffs))
	removedBefore := make([]time.Time, 0, len(cutoffs))
	for id, cutoff := range cutoffs {
		ids = append(ids, id)
		removedBefore = append(removedBefore, cutoff)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM user_watch_history h
		USING unnest($3::text[], $4::timestamptz[]) AS c(media_item_id, removed_before)
		WHERE h.user_id = $1
		  AND h.profile_id = $2
		  AND h.media_item_id = c.media_item_id
		  AND h.watched_at <= c.removed_before
	`, s.userID, profileID, ids, removedBefore); err != nil {
		return fmt.Errorf("deleting removed history rows: %w", err)
	}
	return s.deleteClearedProgress(ctx, tx, profileID, mediaItemIDs)
}

// clearWatchedState raises the watched-state cutoff and deletes the progress
// rows. The plays stay listed in history; at or before the cutoff they no
// longer count as watched, and an import of one is skipped.
func (s *PostgresUserStore) clearWatchedState(ctx context.Context, tx pgx.Tx, profileID string, mediaItemIDs []string, clearedAt time.Time) error {
	mediaItemIDs = compactMediaItemIDs(mediaItemIDs)
	if len(mediaItemIDs) == 0 {
		return nil
	}
	if _, err := s.raiseHistoryCutoffs(ctx, tx, profileID, mediaItemIDs, clearedAt, false); err != nil {
		return err
	}
	return s.deleteClearedProgress(ctx, tx, profileID, mediaItemIDs)
}

// raiseHistoryCutoffs moves hidden_before to at, or past the newest play or
// ebook position when one is dated later, under the imported-history lock. A
// device whose clock runs ahead can date either one after at, and a removal
// keeps the ebook position. A removal moves removed_before with it. An unmark
// keeps the listing cutoff: a legacy NULL becomes the old hidden_before it
// stood for, and a new row stores -infinity.
// A removal returns each item's stored removed_before; an unmark returns nil.
func (s *PostgresUserStore) raiseHistoryCutoffs(ctx context.Context, tx pgx.Tx, profileID string, mediaItemIDs []string, at time.Time, removal bool) (map[string]time.Time, error) {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	if err := LockHistoryCutoff(ctx, tx, s.userID, profileID); err != nil {
		return nil, err
	}
	// Snapshot the playback session IDs at the same time as the watermark.
	// A concurrent file split can move a session while we wait for its row.
	// Recheck the owner and session ID on update, not the now-changed item ID.
	// Lock those IDs in the same order as a catalog move, before taking
	// cutoff locks. Locking on the item itself would miss a moved play.
	// A play still in progress has no log row yet. Remember its requested
	// file in this snapshot too, using the actual removal time so a future
	// import cannot hide later plays of a different title after a split.
	rows, err := tx.Query(ctx, `
		WITH target(media_item_id) AS (
			SELECT unnest($3::text[])
		),
		removed_files AS (
			INSERT INTO user_history_removed_files (user_id, profile_id, media_file_id, removed_before)
			SELECT $1, $2, id, $4 FROM (
				SELECT f.id FROM target t JOIN media_files f ON f.episode_id = t.media_item_id
				-- A series and its episodes can select the same file. A new
				-- episode link can also appear after target resolution.
				UNION
				SELECT f.id FROM target t JOIN media_files f ON f.content_id = t.media_item_id
			) files WHERE $5::boolean
			ON CONFLICT (user_id, profile_id, media_file_id) DO UPDATE SET
				removed_before = GREATEST(user_history_removed_files.removed_before, EXCLUDED.removed_before)
		),
		watermark AS (
			SELECT
				t.media_item_id,
				GREATEST($4::timestamptz, COALESCE(MAX(h.watched_at), $4::timestamptz),
					COALESCE(MAX(e.updated_at), $4::timestamptz)) AS hidden_before
			FROM target t
			LEFT JOIN user_watch_history h
			  ON h.user_id = $1
			 AND h.profile_id = $2
			 AND h.media_item_id = t.media_item_id
			LEFT JOIN ebook_reader_progress e
			  ON e.user_id = $1
			 AND e.profile_id = $2
			 AND e.content_id = t.media_item_id
			GROUP BY t.media_item_id
		),
		sessions AS MATERIALIZED (
			SELECT h.session_id FROM admin_playback_history h
			JOIN watermark w ON w.media_item_id = h.media_item_id
			WHERE $5::boolean AND h.user_id = $1 AND h.profile_id = $2
			  AND NOT h.history_removed AND h.started_at <= w.hidden_before
		),
		locked AS (
			SELECT h.session_id FROM admin_playback_history h
			JOIN sessions s ON s.session_id = h.session_id
			WHERE h.user_id = $1 AND h.profile_id = $2 AND NOT h.history_removed
			ORDER BY h.session_id FOR NO KEY UPDATE OF h
		),
		marked AS (
			UPDATE admin_playback_history h SET history_removed = true
			FROM locked s WHERE h.session_id = s.session_id
			RETURNING 1
		)
		INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before, updated_at)
		SELECT $1, $2, media_item_id, hidden_before,
			CASE WHEN $5::boolean THEN hidden_before ELSE '-infinity'::timestamptz END, $4
		FROM watermark CROSS JOIN (SELECT count(*) FROM marked) finished
		ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET
			hidden_before = GREATEST(user_history_hidden_items.hidden_before, EXCLUDED.hidden_before),
			removed_before = GREATEST(
				COALESCE(user_history_hidden_items.removed_before, user_history_hidden_items.hidden_before),
				EXCLUDED.removed_before),
			updated_at = EXCLUDED.updated_at
		RETURNING media_item_id, CASE WHEN $5::boolean THEN removed_before END
	`, profilePlanArgs(s.userID, profileID, mediaItemIDs, at.UTC(), removal)...)
	if err != nil {
		return nil, fmt.Errorf("upserting hidden history items: %w", err)
	}
	defer rows.Close()
	var cutoffs map[string]time.Time
	if removal {
		cutoffs = make(map[string]time.Time, len(mediaItemIDs))
	}
	for rows.Next() {
		var id string
		var removedBefore *time.Time
		if err := rows.Scan(&id, &removedBefore); err != nil {
			return nil, fmt.Errorf("reading hidden history cutoffs: %w", err)
		}
		if removal && removedBefore != nil {
			cutoffs[id] = *removedBefore
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("upserting hidden history items: %w", err)
	}
	return cutoffs, nil
}

func (s *PostgresUserStore) deleteClearedProgress(ctx context.Context, tx pgx.Tx, profileID string, mediaItemIDs []string) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM user_watch_progress
		WHERE user_id = $1
		  AND profile_id = $2
		  AND media_item_id = ANY($3::text[])
	`, s.userID, profileID, mediaItemIDs); err != nil {
		return fmt.Errorf("deleting removed progress rows: %w", err)
	}
	return nil
}

func (s *PostgresUserStore) DeleteHistoryBySource(ctx context.Context, profileID string, mediaItemIDs []string, source userstore.WatchHistorySource) error {
	if len(mediaItemIDs) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM user_watch_history
		WHERE user_id = $1 AND profile_id = $2 AND source = $3 AND media_item_id = ANY($4::text[])`,
		s.userID, profileID, source, mediaItemIDs,
	)
	if err != nil {
		return fmt.Errorf("deleting history by source: %w", err)
	}
	return nil
}

// historyIsHidden reports whether a write at watchedAt is at or before the
// item's removal watermark. Both are compared as timestamptz, to the
// microsecond, so a write later in the same second as a removal stays visible.
func (s *PostgresUserStore) historyIsHidden(
	ctx context.Context,
	profileID, mediaItemID string,
	watchedAt time.Time,
) (bool, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM user_history_hidden_items
			WHERE user_id = $1
			  AND profile_id = $2
			  AND media_item_id = $3
			  AND hidden_before >= $4::timestamptz
		)
	`, s.userID, profileID, mediaItemID, watchedAt).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking hidden history item: %w", err)
	}
	return exists, nil
}

func visibleTimestampAfterHiddenTime(at time.Time, hiddenBefore sql.NullTime) string {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC()
	if !hiddenBefore.Valid || at.After(hiddenBefore.Time) {
		return timeToString(at)
	}
	return timeToString(hiddenBefore.Time.UTC().Add(time.Second))
}

func compactMediaItemIDs(mediaItemIDs []string) []string {
	result := make([]string, 0, len(mediaItemIDs))
	seen := make(map[string]struct{}, len(mediaItemIDs))
	for _, mediaItemID := range mediaItemIDs {
		mediaItemID = strings.TrimSpace(mediaItemID)
		if mediaItemID == "" {
			continue
		}
		if _, ok := seen[mediaItemID]; ok {
			continue
		}
		seen[mediaItemID] = struct{}{}
		result = append(result, mediaItemID)
	}
	return result
}
