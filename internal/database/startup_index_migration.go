package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
)

// Goose passes the ApplyVersion context to RunDB. Only a boot that can
// actually defer the build uses the short lock wait.
type deferBusyIndexKey struct{}

var errStartupIndexBusy = errors.New("startup index lock unavailable")

func isDeferrableIndexMigration(version int64) bool {
	return version == episodeSortIndexesVersion || version == movieMarkerScanIndexVersion
}

// startupMigrationBusy only defers a failure from the migration body. An
// unlock, rollback, or connection error joined to it still fails startup.
func startupMigrationBusy(version int64, err error) bool {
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
	if version == episodeSortKeysVersion {
		pgErr, ok := errors.AsType[*pgconn.PgError](failed.Err)
		return ok && pgErr.Code == "SL723"
	}
	return isDeferrableIndexMigration(version) && errors.Is(failed.Err, errStartupIndexBusy)
}

func withConcurrentIndexConnection(ctx context.Context, db *sql.DB, build func(*sql.Conn) error) (retErr error) {
	// CONCURRENTLY must run outside a transaction. Pin the session and
	// restore its lock timeout before returning it to the pool.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if ctx.Value(deferBusyIndexKey{}) == nil {
		return build(conn)
	}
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
	err = build(conn)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return errStartupIndexBusy
	}
	return err
}
