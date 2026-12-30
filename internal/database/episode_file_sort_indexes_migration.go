package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
)

const (
	episodeSortKeysVersion    = 20261228094857
	episodeSortIndexesVersion = 20261229182459
	// Replaces the refresh function that the sort keys migration creates.
	episodeFilesOnceVersion = 20261230030811
)

// Goose passes the ApplyVersion context to RunDB. Limit index lock waits
// only for a boot that can actually defer the build.
type deferEpisodeIndexesKey struct{}

var errEpisodeIndexBusy = errors.New("episode sort index lock unavailable")

// Only defer a failure from the migration body. An unlock, rollback or
// connection error joined to it must still fail startup.
func episodeSortBusy(version int64, err error) bool {
	failed, ok := errors.AsType[*goose.PartialError](err)
	if !ok {
		return false
	}
	if _, joined := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); joined {
		return false
	}
	switch version {
	case episodeSortKeysVersion:
		pgErr, ok := errors.AsType[*pgconn.PgError](failed.Err)
		return ok && pgErr.Code == "SL723"
	case episodeSortIndexesVersion:
		return errors.Is(failed.Err, errEpisodeIndexBusy)
	}
	return false
}

// Build outside the backfill transaction so readers and file writers can
// resume, and keep completed indexes if startup was interrupted.
func episodeFileSortIndexesMigration() *goose.Migration {
	indexes := []struct {
		name, direct, serving string
		descending            bool
	}{
		{"idx_episode_catalog_entries_direct_resolution", "direct_resolution_rank", "max_resolution_rank", true},
		{"idx_episode_catalog_entries_direct_bitrate", "direct_bitrate", "max_bitrate", true},
		{"idx_episode_catalog_entries_direct_resolution_asc", "direct_resolution_rank", "max_resolution_rank", false},
		{"idx_episode_catalog_entries_direct_bitrate_asc", "direct_bitrate", "max_bitrate", false},
	}
	m := goose.NewGoMigration(
		episodeSortIndexesVersion,
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) (retErr error) {
			// CONCURRENTLY must run outside a transaction. Pin the session
			// and restore its lock timeout before handing it back to the pool.
			conn, err := db.Conn(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			if ctx.Value(deferEpisodeIndexesKey{}) != nil {
				var prior string
				if err := conn.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&prior); err != nil {
					return err
				}
				defer func() {
					reset, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					defer cancel()
					if _, err := conn.ExecContext(reset, "SELECT set_config('lock_timeout', $1, false)", prior); err != nil {
						retErr = errors.Join(retErr, err)
					}
				}()
				if _, err := conn.ExecContext(ctx, "SET lock_timeout = '1s'"); err != nil {
					return err
				}
			}
			for _, index := range indexes {
				build := fmt.Sprintf(`CREATE INDEX CONCURRENTLY %s ON public.episode_catalog_entries (
					media_folder_id,
					public.episode_catalog_file_order(CASE WHEN file_sort_override THEN %s ELSE %s END, %t),
					sort_key, episode_id
				)`, index.name, index.direct, index.serving, index.descending)
				if err := ensureIndexConcurrently(ctx, conn, "public."+index.name, build); err != nil {
					return episodeIndexError(err)
				}
			}
			_, err = conn.ExecContext(ctx, "ANALYZE public.episode_catalog_entries")
			return episodeIndexError(err)
		}},
		&goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
			for _, index := range indexes {
				if _, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public."+index.name); err != nil {
					return err
				}
			}
			return nil
		}},
	)
	m.Source = "20261229182459_episode_direct_file_sort_indexes.go"
	return m
}

func episodeIndexError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return errEpisodeIndexBusy
	}
	return err
}

// needsEpisodeSortKeys reports whether a migration can only run after the sort
// keys migration. While the busy catalog keeps that one pending, they wait too.
func needsEpisodeSortKeys(version int64) bool {
	return version == episodeSortIndexesVersion || version == episodeFilesOnceVersion
}

// CanDeferMigrations reports whether a server can start and accept writes
// without applying any of these pending versions. In that case the same
// pending versions on the next start do not prove a failed upgrade.
func CanDeferMigrations(pending []int64) bool {
	for _, v := range pending {
		if v != episodeSortKeysVersion && !needsEpisodeSortKeys(v) {
			return false
		}
	}
	return len(pending) != 0
}

// A deferred upgrade keeps its pre-upgrade backup until it completes.
// Avoid accumulating another dump on every busy restart when only the
// episode sort is pending. This probe never authorizes a migration: a
// writer arriving during backup is still handled by the migrations.
func onlyBusyEpisodeSort(ctx context.Context, p *migrationProvider) (bool, error) {
	statuses, err := p.Status(ctx)
	if err != nil {
		return false, err
	}
	var pending []int64
	for _, s := range statuses {
		if s.State == goose.StatePending {
			pending = append(pending, s.Source.Version)
		}
	}
	if !CanDeferMigrations(pending) {
		return false, nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	probe := "LOCK TABLE public.episode_catalog_entries IN SHARE UPDATE EXCLUSIVE MODE NOWAIT"
	if slices.Contains(pending, episodeSortKeysVersion) {
		probe = `LOCK TABLE public.media_files, public.episodes, public.media_items IN SHARE MODE NOWAIT;
			LOCK TABLE public.episode_libraries IN SHARE ROW EXCLUSIVE MODE NOWAIT;
			LOCK TABLE public.episode_catalog_entries IN ACCESS EXCLUSIVE MODE NOWAIT`
	}
	_, err = tx.ExecContext(ctx, probe)
	if rollback := tx.Rollback(); rollback != nil {
		return false, errors.Join(err, rollback)
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return true, nil
	}
	return false, err
}
