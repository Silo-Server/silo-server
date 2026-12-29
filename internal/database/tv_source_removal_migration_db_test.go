package database

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/migrations"
)

// The migrations that bring removal of unlisted live channels must not
// rewrite tv_channels, which can hold hundreds of thousands of rows: a
// channel already absent keeps its row as it was (a missing absent clock
// counts from the migration), and the index is built concurrently, valid
// afterwards. The test migrates its own database to just before them.
func TestTVSourceRemovalMigrationRewritesNoChannelDB(t *testing.T) {
	const before, after = 20261209193012, 20261209214504
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("silo_tv_removal_migration_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	}()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	provider, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = provider.Close() }()
	if _, err := provider.UpTo(ctx, before); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tv_sources (id, kind, name) VALUES ('src', 'playlist', 'A source');
		INSERT INTO tv_channels (id, source_id, source_channel_id, name, present)
		SELECT 'c' || n, 'src', 'id:' || n, 'Channel ' || n, n % 2 = 0 FROM generate_series(1, 20) n`); err != nil {
		t.Fatal(err)
	}
	versions := func() map[string]string {
		rows, err := pool.Query(ctx, `SELECT id, xmin::text FROM tv_channels`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{ id, xmin string }, error) {
			var v struct{ id, xmin string }
			err := row.Scan(&v.id, &v.xmin)
			return v, err
		})
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, v := range out {
			m[v.id] = v.xmin
		}
		return m
	}
	was := versions()
	if _, err := provider.UpTo(ctx, after); err != nil {
		t.Fatal(err)
	}
	for id, xmin := range versions() {
		if was[id] != xmin {
			t.Errorf("channel %s rewritten by the migration", id)
		}
	}
	var valid bool
	if err := pool.QueryRow(ctx, `SELECT i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE c.relname = 'tv_channels_absent_idx'`).Scan(&valid); err != nil || !valid {
		t.Fatalf("tv_channels_absent_idx: valid %v, %v", valid, err)
	}
}
