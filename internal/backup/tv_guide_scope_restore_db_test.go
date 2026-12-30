package backup

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/migrations"
)

// TestFullRestoreKeepsGuideScopesDB: a guide limited to some live sources is
// limited to the same ones after a full restore: without them it would match
// nothing, and without its scope it would fill other playlists' channels. A
// backup from before guides had a scope restores each for every live source.
// Each case takes seconds: it dumps and restores a whole database.
func TestFullRestoreKeepsGuideScopesDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before []string
		want   string
	}{
		{"limited", []string{
			`INSERT INTO tv_epg_source_scope (epg_source_id, source_id) VALUES ('own', 'a'), ('own', 'b')`,
			`UPDATE tv_epg_sources SET scope = 'sources' WHERE id = 'own'`,
		}, "sources a,b"},
		{"older backup", []string{
			`DROP TABLE tv_epg_source_scope`,
			`ALTER TABLE tv_epg_sources DROP COLUMN scope`,
			`ALTER TABLE tv_channel_guide_misses DROP COLUMN last_missed_at`,
			`DELETE FROM goose_db_version WHERE version_id = 20261229163621`,
		}, "all "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source, sourceURL := backuptest.Database(t)
			dbExec(t, source, `INSERT INTO server_settings (key, value) VALUES ($1, $2)`, serveridentity.Key, keyBackupServerID)
			dbExec(t, source, `INSERT INTO tv_sources (id, kind, name) VALUES ('a', 'playlist', 'a'), ('b', 'playlist', 'b'), ('c', 'playlist', 'c')`)
			dbExec(t, source, `INSERT INTO tv_epg_sources (id, name) VALUES ('own', 'own')`)
			for _, sql := range tc.before {
				dbExec(t, source, sql)
			}
			r := backupKeys(t, source, sourceURL)

			live, liveURL := backuptest.Database(t)
			live.Close()
			validate := r.validate
			validate.AcceptLostCredentials = true
			r.swap(t, liveURL, validate)

			restored := openPool(t, liveURL)
			// As the server's next start does.
			if err := database.MigrateOnly(t.Context(), restored, migrations.FS, "sql"); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := restored.QueryRow(t.Context(), `SELECT scope || ' ' || (SELECT COALESCE(string_agg(l.source_id, ',' ORDER BY l.source_id), '')
				FROM tv_epg_source_scope l WHERE l.epg_source_id = s.id) FROM tv_epg_sources s WHERE id = 'own'`).Scan(&got); err != nil || got != tc.want {
				t.Errorf("the restored guide has the scope %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
