package database

import (
	"context"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/migrations"
)

// Startup leaves 20261228094857 pending when the catalog is busy at startup. A
// later migration that replaces refresh_episode_catalog_entry still runs then:
// the function names columns that don't exist yet, and the next startup's
// 20261228094857 puts its own body back.
func TestFilesOnceAfterDeferredSortKeysDB(t *testing.T) {
	ctx := t.Context()
	pool := startupTestDatabase(t)
	p, err := newMigrationProvider(pool, migrations.FS, "sql")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	if _, err := p.UpTo(ctx, 20261227083827); err != nil {
		t.Fatal(err)
	}
	t.Setenv(migrationTimeoutEnv, "20s")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "LOCK media_files IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	if err := MigrateAtStartup(ctx, pool, migrations.FS, "sql", StartupOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(context.Background())
	for _, sql := range []string{
		`INSERT INTO media_folders(id,type,name,enabled) VALUES(9001,'series','x',true)`,
		`INSERT INTO media_items(content_id,type,title) VALUES('s','series','S')`,
		`INSERT INTO seasons(content_id,series_id,season_number,title) VALUES('se','s',1,'x')`,
		`INSERT INTO episodes(content_id,series_id,season_id,season_number,episode_number,title) VALUES('e','s','se',1,1,'E')`,
		`INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,resolution) VALUES('s','e',9001,'/x.mkv','720p')`,
		`INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES('e',9001) ON CONFLICT DO NOTHING`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Errorf("while the sort keys are pending: %s: %v", sql[:40], err)
		}
	}
	if err := MigrateAtStartup(ctx, pool, migrations.FS, "sql", StartupOptions{}); err != nil {
		t.Fatal(err)
	}
	var body string
	if err := pool.QueryRow(ctx, `SELECT pg_get_functiondef('refresh_episode_catalog_entry'::regproc)`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "serving AS MATERIALIZED") {
		t.Error("the next startup put the old function back, and nothing will replace it again")
	}
}
