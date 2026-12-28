package sourcestore

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// The removal window (livetv.Source.RemoveUnlistedAfterDays) counts on a
// source's removal clock: seconds it has been on and refreshing
// successfully, which only a successful refresh moves, on the database's
// clock. A channel going absent records the clock (tv_channels.absent_clock;
// none, from before there was a clock, is 0), and a refresh that moved the
// clock removes the absent channels whose count reached the window and that
// two such refreshes have not listed, or one at a window of 0: the source
// numbers them (tv_sources.counted_refreshes), and a channel records the
// first that did not list it (tv_channels.absent_from_refresh; none, from
// before there was a count, is 1).

// Bounds on what one gap between two successful refreshes adds to the
// removal clock: two refresh intervals and a day, whichever is less, and a
// day for a source refreshed by hand. Time the server was down, or had live
// TV off, and refreshes did not run, counts that much and no more.
const (
	maxCountedIntervals = 2
	maxCountedGap       = 24 * 60 * 60
)

// seenToRemove is how many refreshes that moved the clock must not have
// listed a channel before it is removed past a window above 0.
const seenToRemove = 2

// removalClock is a source's removal clock after a refresh moved it: its
// count, when it was moved (nil when it is stopped: the source is off), and
// how many refreshes have moved it.
type removalClock struct {
	clock     int64
	at        *time.Time
	refreshes int64
}

// moveRemovalClock moves the removal clock of a source on at a successful
// refresh. When running (the source is on, its last refresh succeeded, and
// the shrink gate judged this one), the whole seconds since the clock last
// reached are added, at most the bound of the interval in force when the gap
// began (removal_clock_interval); a gap within it keeps its fraction of a
// second for the next. Else nothing is, and the clock starts again from
// here, or stays stopped while the source is off. The interval in force now
// bounds the next gap.
func moveRemovalClock(ctx context.Context, tx pgx.Tx, sourceID string, running bool) (removalClock, error) {
	var c removalClock
	err := tx.QueryRow(ctx, `
		WITH gap AS (
			SELECT floor(extract(epoch FROM now() - removal_clock_at))::bigint AS whole,
				CASE WHEN removal_clock_interval > 0 THEN LEAST($3 * removal_clock_interval::bigint, $4) ELSE $4 END AS bound
			FROM tv_sources WHERE id = $1)
		UPDATE tv_sources s SET removal_clock = s.removal_clock + CASE WHEN $2 THEN LEAST(GREATEST(gap.whole, 0), gap.bound) ELSE 0 END,
			removal_clock_at = CASE WHEN NOT s.enabled THEN NULL
				WHEN $2 AND gap.whole BETWEEN 0 AND gap.bound THEN s.removal_clock_at + make_interval(secs => gap.whole::double precision)
				ELSE now() END,
			removal_clock_interval = s.refresh_interval_seconds,
			counted_refreshes = s.counted_refreshes + CASE WHEN $2 THEN 1 ELSE 0 END,
			interrupted_refreshes = CASE WHEN $2 THEN 0 ELSE s.interrupted_refreshes END
		FROM gap WHERE s.id = $1 RETURNING s.removal_clock, s.removal_clock_at, s.counted_refreshes`,
		sourceID, running, maxCountedIntervals, maxCountedGap).Scan(&c.clock, &c.at, &c.refreshes)
	return c, dbError(err)
}

// absentFrom is the counted refresh from which a channel this refresh marks
// absent is missed: this one when it moved the clock, else the next.
func (c removalClock) absentFrom(running bool) int64 {
	if running {
		return c.refreshes
	}
	return c.refreshes + 1
}

// removalMark is the refresh a removal follows, as it left its source:
// each removal batch goes on only while the source is still so.
type removalMark struct {
	generation int64
	days       int
	clock      int64
	at         time.Time
	refreshes  int64
}

// dueForRemoval reads a batch of a source's channels whose count reached
// the window: absent since a removal clock of $2 or less, and missed from
// counted refresh $4 or earlier. It reads them off tv_channels_absent_idx in
// the index's own order.
const dueForRemoval = `SELECT id FROM tv_channels WHERE source_id = $1 AND NOT present AND COALESCE(absent_clock, 0) <= $2
	AND COALESCE(absent_from_refresh, 1) <= $4 ORDER BY COALESCE(absent_clock, 0), id LIMIT $3`

// missedSince is the latest counted refresh a channel may have been missed
// from for the refresh mark left to remove it: seenToRemove of them must
// have missed it, any at a window of 0.
func (m removalMark) missedSince() int64 {
	if m.days == 0 {
		return math.MaxInt64
	}
	return m.refreshes - (seenToRemove - 1)
}

// removeUnlistedAfter deletes, after a refresh that moved the source's
// removal clock, the channels of the source whose count reached its window,
// and answers how many. It says how many in the log and tells viewers of
// the collections that listed them. A failure leaves the rest for the next
// refresh: the refresh itself stands.
func (s *Store) removeUnlistedAfter(ctx context.Context, sourceID string, mark removalMark) int {
	removed, collections, err := s.removeUnlisted(ctx, sourceID, mark)
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "a live source's unlisted channels were not all removed; the next refresh goes on", "component", "tv",
			"source_id", sourceID, "removed", removed, "error", err)
	}
	if len(collections) > 0 && s.CollectionsChanged != nil {
		s.CollectionsChanged(ctx, collections)
	}
	if removed > 0 {
		slog.InfoContext(ctx, "removed channels a live source no longer lists", "component", "tv", "source_id", sourceID,
			"removed", removed, "after_days", mark.days)
	}
	return removed
}

// removeUnlisted deletes the channels past their window, removeChunk a
// transaction. Each batch locks the source as a refresh does and goes on
// only while it is as mark left it: on, its refreshes ok, at the same
// address and window, its clock not moved and no refresh counted since. Anything else stops the
// removal, and the next refresh that moves the clock decides. Each channel
// goes with everything that hangs off it, by cascade: its address,
// programs, favorites, rule and places in collections, whose revisions move
// as a channel's own delete moves them (tv.Repository.DeleteChannel), and
// whose ids are answered. An uploaded logo's directory is queued for the
// collector (internal/blobgc) in the same transaction, two days out, past
// the day and a half a URL handed out for it can last.
func (s *Store) removeUnlisted(ctx context.Context, sourceID string, mark removalMark) (removed int, collections []string, err error) {
	cutoff := mark.clock - int64(mark.days)*24*60*60
	for {
		var due []string
		err := s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
			var still bool
			err := tx.QueryRow(ctx, `SELECT true FROM tv_sources WHERE id = $1 AND kind <> 'scheduled' AND enabled AND status = 'ok'
					AND config_generation = $2 AND remove_unlisted_after_days = $3 AND removal_clock = $4 AND removal_clock_at = $5
					AND counted_refreshes = $6
				FOR NO KEY UPDATE`, sourceID, mark.generation, mark.days, mark.clock, mark.at, mark.refreshes).Scan(&still)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, dbError(err)
			}
			rows, err := tx.Query(ctx, dueForRemoval, sourceID, cutoff, removeChunk, mark.missedSince())
			if err != nil {
				return nil, dbError(err)
			}
			if due, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(due) == 0 {
				return nil, dbError(err)
			}
			// Locked in id order, as every writer of several channels locks
			// them.
			rows, err = tx.Query(ctx, `SELECT id FROM tv_channels WHERE id = ANY($1) AND NOT present ORDER BY id FOR UPDATE`, due)
			if err != nil {
				return nil, dbError(err)
			}
			batch, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return nil, dbError(err)
			}
			rows, err = tx.Query(ctx, `
				WITH listing AS (
					SELECT c.id FROM tv_collections c
					WHERE c.id IN (SELECT collection_id FROM tv_collection_channels WHERE channel_id = ANY($1)
						UNION ALL SELECT collection_id FROM tv_collection_left_out WHERE channel_id = ANY($1))
					ORDER BY c.id FOR UPDATE OF c
				)
				UPDATE tv_collections SET revision = revision + 1, updated_at = now()
				WHERE id IN (SELECT id FROM listing) RETURNING id`, batch)
			if err != nil {
				return nil, dbError(err)
			}
			listing, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return nil, dbError(err)
			}
			if err := queueUploadedLogos(ctx, tx, batch); err != nil {
				return nil, err
			}
			tag, err := tx.Exec(ctx, `DELETE FROM tv_channels WHERE id = ANY($1)`, batch)
			if err != nil {
				return nil, dbError(err)
			}
			return func() {
				removed += int(tag.RowsAffected())
				collections = append(collections, listing...)
			}, nil
		})
		if err != nil || len(due) < removeChunk {
			slices.Sort(collections)
			return removed, slices.Compact(collections), err
		}
	}
}

// queueUploadedLogos queues for the collector (internal/blobgc) the logo
// directory of each of channels an administrator uploaded a logo to, in the
// transaction that deletes them, two days out: past the day and a half a
// URL handed out for it can last, so viewers told of the delete are never
// handed a logo that is gone.
func queueUploadedLogos(ctx context.Context, tx pgx.Tx, channels []string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO blob_gc_queue (prefix, not_before)
		SELECT 'tv-channel-images/' || id || '/', now() + interval '48 hours' FROM tv_channels
		WHERE id = ANY($1) AND artwork_ref <> ''
		ON CONFLICT (prefix) DO UPDATE SET not_before = GREATEST(blob_gc_queue.not_before, EXCLUDED.not_before)`, channels)
	return dbError(err)
}
