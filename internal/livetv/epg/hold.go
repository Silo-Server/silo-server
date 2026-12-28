package epg

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// RecordForcedRefresh records in the audit log an administrator's refresh
// of the guide source published past the shrink gate
// (livetv.ShouldHoldGuide), with the source's status as it was: one row a
// request. The force itself is the refresh's own (RefreshReport), never
// stored.
func (s *Store) RecordForcedRefresh(ctx context.Context, id string) error {
	var audit *auditmutation.Entry
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The acting accounts first, as every audited write locks them.
		if err := auditmutation.LockActors(ctx, tx); err != nil {
			return err
		}
		var status livetv.SourceStatus
		err := tx.QueryRow(ctx, `SELECT status FROM tv_epg_sources WHERE id = $1`, id).Scan(&status)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return livetv.ErrNotFound
		case err != nil:
			return err
		}
		audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVGuideSourceRefreshForced, auditmutation.TargetTVGuideSource, id,
			http.StatusAccepted, auditmutation.Changes(nil, map[string]any{"force": true, "status": string(status)}))
		return err
	})
	if errors.Is(err, livetv.ErrNotFound) {
		return err
	}
	if err != nil {
		return storeError(err)
	}
	publishAudit(ctx, audit)
	return nil
}

// holdGuide holds a document that shrank (livetv.ShouldHoldGuide) or
// expired while the published guide still has future programs. It records
// what the refresh read and the caller publishes nothing.
// It answers nil, publishing it, when the refresh is forced (an
// administrator's, for this read only), or when the source's address
// changed since it last published (or it never did). A refresh of a config
// an administrator has replaced since it was read is livetv.ErrStale, and
// records nothing.
func (s *Store) holdGuide(ctx context.Context, id string, generation int64, stats livetv.GuideStats, expired, force bool,
	now time.Time) (held *livetv.HeldError, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var (
			current, published int64
			channels, programs int
			status             livetv.SourceStatus
			since, last        *time.Time
		)
		err := tx.QueryRow(ctx, `SELECT config_generation, published_generation, channel_count, program_count, status, held_since, last_refresh_at
			FROM tv_epg_sources WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&current, &published, &channels, &programs, &status, &since, &last)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return livetv.ErrNotFound
		case err != nil:
			return err
		case current != generation:
			return livetv.ErrStale
		}
		if force || published != generation {
			return nil
		}
		code := livetv.HeldShrank
		if !livetv.ShouldHoldGuide(channels, stats.Channels, programs, stats.Programs) {
			if !expired {
				return nil
			}
			// Check the published schedule, including channels since
			// switched off. Rows for past shows do not mean a guide still
			// has programming to lose.
			var future bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
				SELECT FROM tv_epg_programs WHERE epg_source_id = $1 AND start_at >= $2
			)`, id, now).Scan(&future); err != nil || !future {
				return err
			}
			code = livetv.HeldExpired
		}
		first, report := livetv.HoldStart(status, since, last, now)
		if _, err := tx.Exec(ctx, `UPDATE tv_epg_sources SET status = 'held', status_code = $2, last_refresh_at = $3, held_channels = $4,
				held_programs = $5, held_since = $6, failing_since = NULL, consecutive_failures = 0
			WHERE id = $1`, id, code, now, stats.Channels, stats.Programs, first); err != nil {
			return err
		}
		held = &livetv.HeldError{Code: code, From: channels, To: stats.Channels, FromPrograms: programs, ToPrograms: stats.Programs,
			Since: first, Report: report}
		return nil
	})
	if errors.Is(err, livetv.ErrNotFound) || errors.Is(err, livetv.ErrStale) {
		return nil, err
	}
	return held, storeError(err)
}
