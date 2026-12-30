package epg

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// recordFailure updates the schedule only for the address the refresh read.
// A replacement during a failed read gets the same retry as a successful read.
func (s *Store) recordFailure(ctx context.Context, id string, generation int64, code string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE tv_epg_sources SET status = 'failed', status_code = $3, last_refresh_at = now(),
			consecutive_failures = CASE WHEN status = 'failed' THEN consecutive_failures + 1 ELSE 1 END,
			failing_since = CASE WHEN status = 'failed' THEN COALESCE(failing_since, last_refresh_at, now()) ELSE now() END
		WHERE id = $1 AND config_generation = $2`, id, generation, code)
	if err != nil {
		return storeError(err)
	}
	if tag.RowsAffected() == 0 {
		return livetv.ErrStale
	}
	return nil
}

// RecordPublished records a refresh that published generation: status ok,
// its counts, and generation as the published one, which is the one the
// refresh read, not the one the source has now if an administrator saved a
// new address since: the source then stays as that save left it, due at
// once. published and early are what it published and when to read the source
// again before its interval is up; missing, the channels whose guide channel
// its document left out (recordMisses).
func (s *Store) RecordPublished(ctx context.Context, id string, generation int64, stats livetv.GuideStats, published livetv.PublishResult,
	early livetv.GuideEarly, missing []string) error {
	recorded := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
		UPDATE tv_epg_sources SET channel_count = $3, program_count = $4, published_generation = $2,
			channels_lost = $5, channels_gained = $6, last_success_at = now(),
			status = CASE WHEN config_generation = $2 THEN 'ok' ELSE status END,
			status_code = CASE WHEN config_generation = $2 THEN '' ELSE status_code END,
			last_refresh_at = CASE WHEN config_generation = $2 THEN now() ELSE last_refresh_at END,
			held_channels = 0, held_programs = 0, held_since = NULL, failing_since = NULL, consecutive_failures = 0,
			early_refresh_at = $7, listings_until = $8, early_idle_at = $9
		WHERE id = $1 AND published_generation <= $2`, id, generation, stats.Channels, stats.Programs, published.Lost, published.Gained,
			early.EarlyRefreshAt, early.ListingsUntil, early.EarlyIdleAt)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		recorded = true
		return s.recordMisses(ctx, tx, id, missing)
	})
	if err != nil {
		return storeError(err)
	}
	if !recorded {
		// Gone, or a later generation was published meanwhile (another
		// server's refresh after a new address), whose record stays.
		_, err := s.GetGuideSource(ctx, id)
		return err
	}
	return nil
}

// listedKeys are the ids of the guide channels the source's last applied
// document listed.
func (s *Store) listedKeys(ctx context.Context, id string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT channel_key FROM tv_epg_source_channels WHERE epg_source_id = $1`, id)
	if err != nil {
		return nil, storeError(err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, storeError(err)
	}
	listed := make(map[string]bool, len(keys))
	for _, key := range keys {
		listed[key] = true
	}
	return listed, nil
}

// refreshRoundLock is held by the server whose scheduled round reads the
// guide sources that are due.
const refreshRoundLock int64 = 0x53494C4F47554944 // "SILOGUID"

// TryRefreshRound claims the scheduled round of guide refreshes for this
// server, and reports false while another server runs one. The claim is a
// session of its own outside the pool: it ends with the server that holds it.
// The caller releases it.
func (s *Store) TryRefreshRound(ctx context.Context) (*pglock.SessionLock, bool, error) {
	return pglock.TryAcquireSession(ctx, s.pool, refreshRoundLock)
}

// Due lists the enabled guide sources with an address whose next refresh
// has come at now: livetv.NextRefresh, or the early one its last publication
// asked for.
func (s *Store) Due(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, status, last_refresh_at, consecutive_failures, refresh_interval_seconds, early_refresh_at FROM tv_epg_sources
		WHERE enabled AND config_ciphertext <> '' ORDER BY id`)
	if err != nil {
		return nil, storeError(err)
	}
	type scheduled struct {
		livetv.RefreshState
		Early *time.Time
	}
	sources, err := pgx.CollectRows(rows, pgx.RowToStructByPos[scheduled])
	if err != nil {
		return nil, storeError(err)
	}
	var due []string
	for _, source := range sources {
		at, ok := source.Next()
		if source.Status == livetv.SourceOK && source.Early != nil && source.Early.Before(at) {
			at = *source.Early
		}
		if ok && !at.After(now) {
			due = append(due, source.ID)
		}
	}
	return due, nil
}
