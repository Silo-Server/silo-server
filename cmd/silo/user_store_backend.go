package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errSQLiteUserStore = errors.New("this server uses SQLite for user data (userdb.backend=sqlite), which this release no longer supports. Nothing was changed; the previous release still works. To upgrade, set userdb.backend to postgres via the previous release's admin settings API or SQL (not in the admin pages), then start this release again. Accounts and the library stay in PostgreSQL; profiles, watch history, lists, and settings start empty, and the SQLite files in /var/lib/silo/userdb (inside the container) stay untouched.") //nolint:staticcheck // shown to operators as written

// checkUserStoreBackend refuses a server that still keeps its user data in
// SQLite. Without it the server would start on the empty PostgreSQL tables and
// every profile and its history would look lost. Call it before migrating, so
// the previous release can still start.
func checkUserStoreBackend(ctx context.Context, pool *pgxpool.Pool) error {
	// A new database has no settings table yet.
	var settings bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.server_settings') IS NOT NULL`).Scan(&settings); err != nil {
		return fmt.Errorf("looking for the settings table: %w", err)
	}
	if !settings {
		return nil
	}
	var backend string
	err := pool.QueryRow(ctx, `SELECT value FROM public.server_settings WHERE key = 'userdb.backend'`).Scan(&backend)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading userdb.backend: %w", err)
	}
	if backend == "sqlite" {
		return errSQLiteUserStore
	}
	return nil
}
